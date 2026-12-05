package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mtgban/api-gatewahy/apiaccess"
	"github.com/mtgban/api-gatewahy/clientip"
	"github.com/mtgban/mtgban-website/ratelimit"
	"golang.org/x/time/rate"
)

// Upstream is one game backend.
type Upstream struct {
	URL    *url.URL
	Secret []byte
}

// Meter receives one Usage per proxied request. Record must not block.
type Meter interface {
	Record(u apiaccess.Usage)
}

// Options configure a Handler.
type Options struct {
	Games          map[string]Upstream
	GatewayEmail   string
	Link           string
	ClientIPHeader string
	// PerKeyRate and PerKeyBurst throttle per account, so extra keys on one account share the allowance.
	PerKeyRate  float64
	PerKeyBurst int
	// PerKeyHistoryRate and PerKeyHistoryBurst throttle history routes per account, apart from prices.
	PerKeyHistoryRate  float64
	PerKeyHistoryBurst int
	// PerIPRate and PerIPBurst throttle by client address before any key is looked up.
	PerIPRate       float64
	PerIPBurst      int
	UpstreamTimeout time.Duration
	SigTTL          time.Duration
	Now             func() time.Time
}

// Handler is the /v1/ and /v2/ gateway.
type Handler struct {
	opts    Options
	games   map[string]Upstream
	proxies map[string]*httputil.ReverseProxy
	res     *Resolver
	meter   Meter
	limiter *accountLimiter
	// historyLimiter throttles history routes apart from prices, on the same account key.
	historyLimiter *accountLimiter
	// ipLimiter runs first, so forged keys cannot drive the database.
	ipLimiter *ratelimit.Limiter
	now       func() time.Time
}

// accountLimiter throttles per account and remembers its rate, rounded up to
// a whole request, for the response header.
type accountLimiter struct {
	*ratelimit.Limiter
	perSec int
}

func newLimiter(perSec float64, burst int) *accountLimiter {
	return &accountLimiter{Limiter: ratelimit.NewLimiter(rate.Limit(perSec), burst), perSec: int(math.Ceil(perSec))}
}

// New builds a handler with one reverse proxy per game. Config owns every
// default except Now; a zero or negative rate, burst, timeout or SigTTL errors.
func New(opts Options, res *Resolver, meter Meter) (*Handler, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := opts.validate(); err != nil {
		return nil, err
	}
	h := &Handler{
		opts:           opts,
		games:          opts.Games,
		proxies:        map[string]*httputil.ReverseProxy{},
		res:            res,
		meter:          meter,
		limiter:        newLimiter(opts.PerKeyRate, opts.PerKeyBurst),
		historyLimiter: newLimiter(opts.PerKeyHistoryRate, opts.PerKeyHistoryBurst),
		ipLimiter:      ratelimit.NewLimiter(rate.Limit(opts.PerIPRate), opts.PerIPBurst),
		now:            opts.Now,
	}
	for name, up := range opts.Games {
		h.proxies[name] = h.newProxy(name, up)
	}
	return h, nil
}

// validate rejects the option fields config must have defaulted already.
func (o Options) validate() error {
	switch {
	case o.UpstreamTimeout <= 0:
		return errors.New("UpstreamTimeout (upstream_timeout_seconds) must be positive")
	case o.SigTTL <= 0:
		return errors.New("SigTTL (sig_ttl_seconds) must be positive")
	case o.PerKeyRate <= 0:
		return errors.New("PerKeyRate (per_key_requests_per_sec) must be positive")
	case o.PerKeyBurst <= 0:
		return errors.New("PerKeyBurst (per_key_burst) must be positive")
	case o.PerKeyHistoryRate <= 0:
		return errors.New("PerKeyHistoryRate (per_key_history_requests_per_sec) must be positive")
	case o.PerKeyHistoryBurst <= 0:
		return errors.New("PerKeyHistoryBurst (per_key_history_burst) must be positive")
	case o.PerIPRate <= 0:
		return errors.New("PerIPRate (per_ip_requests_per_sec) must be positive")
	case o.PerIPBurst <= 0:
		return errors.New("PerIPBurst (per_ip_burst) must be positive")
	}
	return nil
}

// GameNames lists configured games sorted.
func (h *Handler) GameNames() []string {
	names := make([]string, 0, len(h.games))
	for n := range h.games {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

type ctxKey struct{}

// proxyParams travel from ServeHTTP to the proxy's Rewrite through the context.
type proxyParams struct {
	sig      string
	path     string
	clientIP string
	game     string
	// kind is the route's kind, which decides what the response may carry.
	kind string
}

// passStatus reports whether the backend's own 400, 404 and 503 reach the
// client, as history and newspaper routes answer with a body of their own.
// 401 and 403 are excluded by the caller, so a signing or mode
// misconfiguration surfaces as a logged 502 rather than reaching the
// customer as their own refusal.
func (p proxyParams) passStatus() bool {
	return p.kind == "history" || p.kind == "newspaper"
}

// paramsFrom returns the proxyParams ServeHTTP stored in ctx, or the zero
// value when there are none.
func paramsFrom(ctx context.Context) proxyParams {
	p, ok := ctx.Value(ctxKey{}).(proxyParams)
	if !ok {
		return proxyParams{}
	}
	return p
}

// newProxy builds the reverse proxy for one game. The game name travels per request.
func (h *Handler) newProxy(_ string, up Upstream) *httputil.ReverseProxy {
	// Clone the default transport so a blackholed upstream still hits a dial
	// and TLS handshake timeout instead of waiting out UpstreamTimeout.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = h.opts.UpstreamTimeout
	transport.MaxIdleConnsPerHost = 16
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			p := paramsFrom(pr.In.Context())
			pr.SetURL(up.URL)
			pr.Out.URL.Path = p.path
			pr.Out.URL.RawPath = ""
			q := pr.In.URL.Query()
			q.Del("sig")
			q.Del("key")
			q.Set("sig", p.sig)
			pr.Out.URL.RawQuery = q.Encode()
			pr.Out.Host = up.URL.Host
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Real-Ip")
			pr.Out.Header.Del("Forwarded")
			if h.opts.ClientIPHeader != "" {
				pr.Out.Header.Del(h.opts.ClientIPHeader)
			}
			// The backends' rate limiter reads X-Forwarded-For, so send the resolved address.
			if p.clientIP != "" {
				pr.Out.Header.Set("X-Forwarded-For", p.clientIP)
			} else {
				pr.Out.Header.Del("X-Forwarded-For")
			}
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		ModifyResponse: func(resp *http.Response) error {
			// Only the gateway's own RateLimit-Limit reaches the client.
			resp.Header.Del("RateLimit-Limit")
			p := paramsFrom(resp.Request.Context())
			// A pass-through answer is one key's paid read, so no shared cache may keep it.
			if p.passStatus() {
				resp.Header.Set("Cache-Control", privateCacheControl(strings.Join(resp.Header.Values("Cache-Control"), ",")))
			}
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusNotModified {
				return nil
			}
			if p.passStatus() && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden &&
				(resp.StatusCode >= 400 && resp.StatusCode < 500 || resp.StatusCode == http.StatusServiceUnavailable) {
				return nil
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return errUpstreamStatus{resp.StatusCode}
			}
			// The backends answer a bad signature with 200 and a body of
			// {"error": "invalid signature"} or "invalid or expired signature".
			if resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
				head := make([]byte, 300)
				n, _ := io.ReadFull(resp.Body, head)
				head = head[:n]
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
				if sigRejected(head) {
					return errSigRejected{}
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p := paramsFrom(r.Context())
			var status errUpstreamStatus
			var netErr net.Error
			switch {
			case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
				// The client went away; there is no one to write to.
			case errors.As(err, &errSigRejected{}):
				log.Printf("gateway: %s: backend rejected gateway signature", p.game)
				writeError(w, http.StatusBadGateway, "upstream rejected gateway signature", p.game)
			case errors.As(err, &status):
				log.Printf("gateway: %s: upstream returned %d for %s", p.game, status.code, p.path)
				writeError(w, http.StatusBadGateway, status.Error(), p.game)
			case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
				log.Printf("gateway: %s: upstream timed out for %s", p.game, p.path)
				writeError(w, http.StatusGatewayTimeout, "upstream timed out", p.game)
			default:
				// Log the error class only; a transport error can carry the minted sig.
				log.Printf("gateway: %s: upstream unavailable for %s: %T", p.game, p.path, err)
				writeError(w, http.StatusBadGateway, "upstream unavailable", p.game)
			}
		},
	}
}

// privateCacheControl makes a Cache-Control value private: public and
// s-maxage go, and every other directive stays, so max-age and no-store
// still bound the client's own cache.
func privateCacheControl(v string) string {
	out := []string{"private"}
	for _, d := range strings.Split(v, ",") {
		d = strings.TrimSpace(d)
		name, _, _ := strings.Cut(strings.ToLower(d), "=")
		if d == "" || name == "public" || name == "private" || name == "s-maxage" {
			continue
		}
		out = append(out, d)
	}
	return strings.Join(out, ", ")
}

// sigRejected reports whether a 200 body is the backends' signature error.
// That error is an object whose first key is "error" with a value starting
// "invalid", so the check is on the shape, not on a substring anywhere in
// the body, which price data could carry.
func sigRejected(head []byte) bool {
	head = bytes.TrimSpace(head)
	for _, prefix := range []string{`{"error": "invalid`, `{"error":"invalid`} {
		if bytes.HasPrefix(head, []byte(prefix)) {
			return true
		}
	}
	return false
}

// bearerKey reads the key from a Bearer Authorization header, else ?key=.
// A Bearer scheme is authoritative even with an empty token, so a bare
// "Bearer" never falls back to ?key=; only a non-Bearer scheme does.
func bearerKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, token, ok := strings.Cut(auth, " ")
		if !ok {
			scheme, token = auth, ""
		}
		if strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(token)
		}
	}
	return r.URL.Query().Get("key")
}

// statusWriter records what the proxy wrote.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the real writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	route, err := ParseRoute(r.URL.Path)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found", "")
		return
	}
	up, ok := h.games[route.Game]
	// h.games aliases the caller's map, so a game can outlive its proxy.
	proxy := h.proxies[route.Game]
	if !ok || proxy == nil {
		writeError(w, http.StatusNotFound, "unknown game", route.Game)
		return
	}

	ip := clientip.FromRequest(r, h.opts.ClientIPHeader)
	// Throttled by address before any key is read, so forged keys cannot drive the database.
	if !h.ipLimiter.Allow(ip) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "too many requests from this address", "")
		return
	}

	plain := bearerKey(r)
	if plain == "" {
		writeError(w, http.StatusUnauthorized, "missing API key", "")
		return
	}
	if !apiaccess.LooksLikeKey(plain) {
		writeError(w, http.StatusUnauthorized, "malformed API key", "")
		return
	}
	hash := apiaccess.HashKey(plain)
	lk, err := h.res.Resolve(r.Context(), hash)
	switch {
	case errors.Is(err, ErrUnknownKey):
		writeError(w, http.StatusUnauthorized, "unknown API key", "")
		return
	case err != nil:
		w.Header().Set("Retry-After", "30")
		writeError(w, http.StatusServiceUnavailable, "key lookup unavailable, try again shortly", "")
		return
	}
	if lk.Key.RevokedAt != nil {
		writeError(w, http.StatusUnauthorized, "revoked API key", "")
		return
	}
	if lk.Account.Status != apiaccess.AccountActive {
		writeError(w, http.StatusUnauthorized, "account suspended", "")
		return
	}

	now := h.now()
	access, ok := Resolve(lk.Entitlements, route.Game, now)
	if !ok {
		writeError(w, http.StatusForbidden, "plan does not include game", route.Game)
		return
	}
	history := route.Kind == "history"
	// DEV_ACCESS is never issued, so a plan carrying it must not mint a signature;
	// a history route needs no scope, every other route does.
	if access.StoreScope == apiaccess.ScopeDev || (!history && access.StoreScope == "") {
		writeError(w, http.StatusForbidden, "plan has no store scope", route.Game)
		return
	}
	for _, m := range route.NeedsModes() {
		if !access.HasMode(m) {
			writeError(w, http.StatusForbidden, "plan does not include mode "+m, route.Game)
			return
		}
	}
	if history && access.LookbackDays <= 0 {
		writeError(w, http.StatusForbidden, "plan has no history lookback", route.Game)
		return
	}

	limiter := h.limiter
	if history {
		limiter = h.historyLimiter
	}
	w.Header().Set("RateLimit-Limit", strconv.Itoa(limiter.perSec))
	if !limiter.Allow("account:" + strconv.FormatInt(lk.Account.ID, 10)) {
		writeError(w, http.StatusTooManyRequests, "too many requests", "")
		return
	}

	sig := mintSig(up, h.opts.Link, h.opts.GatewayEmail, access.StoreScope, access.Modes, access.LookbackDays, now.Add(h.opts.SigTTL))

	params := proxyParams{sig: sig, path: route.BackendPath(), clientIP: ip, game: route.Game, kind: route.Kind}
	ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), ctxKey{}, params), h.opts.UpstreamTimeout)
	defer cancel()

	w.Header().Set("X-MTGBAN-Game", route.Game)
	w.Header().Set("X-MTGBAN-Account", strconv.FormatInt(lk.Account.ID, 10))

	sw := &statusWriter{ResponseWriter: w}
	// The duration is timed on the monotonic clock; the row's Ts is the injected now.
	start := time.Now()
	// Deferred: ReverseProxy panics with ErrAbortHandler when a copy dies mid-stream.
	defer func() {
		status := sw.status
		if status == 0 {
			// Nothing was ever written: the client went away first.
			status = 499
		}
		h.meter.Record(apiaccess.Usage{
			Ts:         now,
			KeyID:      lk.Key.ID,
			AccountID:  lk.Account.ID,
			Game:       route.Game,
			Path:       route.BackendPath(),
			Status:     status,
			Bytes:      sw.bytes,
			DurationMS: int(time.Since(start) / time.Millisecond),
			ClientIP:   ip,
		})
	}()
	proxy.ServeHTTP(sw, r.WithContext(ctx))
}
