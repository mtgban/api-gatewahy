package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mtgban/api-gatewahy/apiaccess"
	"github.com/mtgban/api-gatewahy/apiaccess/apiaccesstest"
	"github.com/mtgban/api-gatewahy/billing"
	"github.com/mtgban/api-gatewahy/billing/billingtest"
	"github.com/mtgban/api-gatewahy/session"
	"github.com/stripe/stripe-go/v84"
)

const starterQuery = "/checkout?package=starter&interval=monthly&games=magic&games=pokemon&stores=cardkingdom&stores=starcitygames&return_to=https%3A%2F%2Fpokemon.mtgban.com%2Fapi-plans"

func TestCheckoutWithoutSessionShowsLoginAndKeepsThePlan(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.do("GET", starterQuery, "")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `name="email"`) || !strings.Contains(body, "À la carte") || !strings.Contains(body, "https://pokemon.mtgban.com/api-login") {
		t.Fatalf("%d %s", rec.Code, body)
	}
	ck := cookieNamed(rec, session.PendingName)
	if ck == nil {
		t.Fatal("no pending cookie")
	}
	pv, err := ts.Sessions.Open(ck.Value, session.PurposePending)
	if err != nil || pv.Get("package") != "starter" || pv.Get("stores") != "cardkingdom,starcitygames" || pv.Get("return_to") != "https://pokemon.mtgban.com/api-plans" {
		t.Errorf("pending %v %v", pv, err)
	}
}

func TestCheckoutRejectsAnInvalidPlan(t *testing.T) {
	ts := newTestServer(t)
	for _, q := range []string{"/checkout?package=nope&games=magic", "/checkout?package=starter&games=magic", "/checkout?package=all_data&games=chess", "/checkout?package=starter&games=magic&stores=cardkingdom&interval=quarterly"} {
		if rec := ts.do("GET", q, ""); rec.Code != 400 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
	if rec := ts.do("GET", "/checkout", ""); rec.Code != 302 || rec.Header().Get("Location") != ts.PricingURL {
		t.Errorf("empty: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestCheckoutConfirmAndPost(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", starterQuery, "", ck)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "$599") || !strings.Contains(body, "Card Kingdom") || !strings.Contains(body, "pokemon") || !strings.Contains(body, `name="csrf" value="`+csrf+`"`) {
		t.Fatalf("confirm: %d %s", rec.Code, body)
	}
	if !strings.Contains(body, `By subscribing you agree to the <a href="https://mtgban.com/api-terms">API Terms of Service</a>.`) {
		t.Errorf("confirm lacks the terms line: %s", body)
	}
	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"monthly"}, "games": {"magic,pokemon"}, "stores": {"cardkingdom,starcitygames"}, "return_to": {"https://pokemon.mtgban.com/api-plans"}}
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 303 || len(f.Sessions) != 1 || rec.Header().Get("Location") != billingtest.CheckoutURL(f.SessionIDs[0]) {
		t.Fatalf("post: %d %q %d", rec.Code, rec.Header().Get("Location"), len(f.Sessions))
	}
	pending := cookieNamed(rec, session.PendingName)
	pv, _ := ts.Sessions.Open(pending.Value, session.PurposePending)
	if pv.Get("return_to") != "https://pokemon.mtgban.com/api-plans" || pv.Get("package") != "starter" || pv.Get("invite") != "" {
		t.Errorf("pending after post %v", pv)
	}
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	if a.StripeCustomerID == "" || f.Customers[a.StripeCustomerID] == nil {
		t.Error("customer not stored")
	}
	if rec := ts.do("POST", "/checkout", strings.Replace(form.Encode(), csrf, "bad", 1), ck); rec.Code != 403 {
		t.Errorf("csrf: %d", rec.Code)
	}
	f.Fail["CreateCheckoutSession"] = errors.New("stripe down")
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "Could not start checkout") || !strings.Contains(rec.Body.String(), "$599") {
		t.Errorf("failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckoutBlocksSecondSubscription(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	a, ck, csrf := ts.signIn(t, "ann@example.com")
	_, _ = ts.store.AddEntitlement(context.Background(), entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS"))

	rec := ts.do("GET", starterQuery, "", ck)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "You already have a plan") || strings.Contains(body, `class="btn"`) {
		t.Fatalf("confirm with existing plan: %d %s", rec.Code, body)
	}

	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"monthly"}, "games": {"magic,pokemon"}, "stores": {"cardkingdom,starcitygames"}}
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "You already have a plan") {
		t.Errorf("post with existing plan: %d %s", rec.Code, rec.Body.String())
	}
}

// planLandsStore reports a Stripe plan to Checkout that the portal's own pre-check did not see.
type planLandsStore struct {
	*apiaccesstest.MemStore
	ent apiaccess.Entitlement
}

func (s planLandsStore) ListEntitlements(context.Context, int64) ([]apiaccess.Entitlement, error) {
	return []apiaccess.Entitlement{s.ent}, nil
}

func TestCheckoutPlanLandingAfterThePreCheck(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	a, ck, csrf := ts.signIn(t, "ann@example.com")
	ts.Checkout.Store = planLandsStore{MemStore: ts.store, ent: entitlementFor(a.ID, "stripe", "BASE_ACCESS")}

	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"monthly"}, "games": {"magic,pokemon"}, "stores": {"cardkingdom,starcitygames"}}
	rec := ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "You already have a plan") || len(f.Sessions) != 0 {
		t.Errorf("post: %d %d %s", rec.Code, len(f.Sessions), rec.Body.String())
	}
}

func TestManySubscriptionsShowsContactMessage(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	a, ck, csrf := ts.signIn(t, "ann@example.com")
	ctx := context.Background()
	_, _ = ts.store.AddEntitlement(ctx, entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS"))
	e2 := entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS")
	e2.ExternalRef = "sub_2"
	_, _ = ts.store.AddEntitlement(ctx, e2)

	const changeQuery = "/checkout?change=1&package=all_data&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	rec := ts.do("GET", changeQuery, "", ck)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "more than one subscription") {
		t.Errorf("checkout change: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.do("POST", "/account/plan", "csrf="+csrf+"&package=all_data&interval=monthly&games=magic", ck)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "more than one subscription") {
		t.Errorf("account plan: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCancelReleasesInvite(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	ctx := context.Background()
	token, _, err := ts.store.CreateInvite(ctx, "quarterly", "ann@example.com", time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	query := "/checkout?package=starter&interval=quarterly&games=magic&games=pokemon&stores=cardkingdom&stores=starcitygames&invite=" + token
	if rec := ts.do("GET", query, "", ck); rec.Code != 200 {
		t.Fatalf("confirm: %d", rec.Code)
	}
	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"quarterly"}, "games": {"magic,pokemon"}, "stores": {"cardkingdom,starcitygames"}, "invite": {token}}
	rec := ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 303 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body.String())
	}
	pending := cookieNamed(rec, session.PendingName)
	if rec := ts.do("GET", "/checkout/cancel", "", ck, pending); rec.Code != 200 {
		t.Fatalf("cancel: %d", rec.Code)
	}
	inv, ok := ts.store.InviteByToken(token)
	if !ok || inv.UsedAt != nil {
		t.Errorf("invite not released: %+v", inv)
	}
	if f.SessionStatus[f.SessionIDs[0]] != stripe.CheckoutSessionStatusExpired {
		t.Errorf("session not expired at Stripe: %v", f.SessionStatus)
	}
	if rec := ts.do("GET", query, "", ck); rec.Code != 200 {
		t.Errorf("resume checkout: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckoutGetFailsClosedOnEntitlementListError(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	_, ck, _ := ts.signIn(t, "ann@example.com")
	ts.store.Fail["ListEntitlements"] = errors.New("db down")
	rec := ts.do("GET", starterQuery, "", ck)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), tryAgainMsg) {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
}

// TestCheckoutPostLogsActivePlanCheckFailure covers item 24: checkoutPost
// must log a store failure instead of dropping it.
func TestCheckoutPostLogsActivePlanCheckFailure(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	ts.store.Fail["ListEntitlements"] = errors.New("db down")
	rec := ts.do("POST", "/checkout", "csrf="+csrf+"&package=all_data&interval=monthly&games=magic", ck)
	if rec.Code != 500 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(ts.logBuf.String(), "db down") {
		t.Errorf("has-plan check failure not logged: %q", ts.logBuf.String())
	}
}

// TestCurrentIntervalForMapsStoreAndStripeFailures covers item 24: a store
// failure is a 500, and a Stripe failure is a 502, neither is a plain 400.
func TestCurrentIntervalForMapsStoreAndStripeFailures(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	_, ck, _ := ts.signIn(t, "ann@example.com")
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	_, _ = ts.store.AddEntitlement(context.Background(), entitlementFor(a.ID, "stripe", "BASE_ACCESS"))
	const changeQuery = "/checkout?change=1&package=all_data&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"

	ts.store.Fail["ListEntitlements"] = errors.New("db down")
	rec := ts.do("GET", changeQuery, "", ck)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), tryAgainMsg) {
		t.Errorf("store failure should be 500: %d %s", rec.Code, rec.Body.String())
	}
	delete(ts.store.Fail, "ListEntitlements")

	// Stripe holds no sub_1, so GetSubscription fails like a Stripe outage.
	rec = ts.do("GET", changeQuery, "", ck)
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), tryAgainMsg) {
		t.Errorf("stripe failure should be 502: %d %s", rec.Code, rec.Body.String())
	}
}

// TestCurrentIntervalForBadMetadataIs500 covers item 24: metadata we wrote
// ourselves being unreadable is our bug, not Stripe's, so it is a 500.
func TestCurrentIntervalForBadMetadataIs500(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	_, ck, _ := ts.signIn(t, "ann@example.com")
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	_, _ = ts.store.AddEntitlement(context.Background(), entitlementFor(a.ID, "stripe", "BASE_ACCESS"))
	f.AddSub(t, "sub_1", "cus_test", stripe.SubscriptionStatusActive, nil, ts.now.AddDate(0, 1, 0))

	const changeQuery = "/checkout?change=1&package=all_data&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	rec := ts.do("GET", changeQuery, "", ck)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), tryAgainMsg) {
		t.Errorf("bad metadata should be 500: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckoutDropsStoresForNonExplicitPackage(t *testing.T) {
	ts := newTestServer(t)
	_, ck, _ := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", "/checkout?package=all_data&games=magic&stores=cardkingdom", "", ck)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "does not take a store list") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckoutWithoutStripeSaysSo(t *testing.T) {
	ts := newTestServer(t)
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	rec := ts.do("POST", "/checkout", "csrf="+csrf+"&package=all_data&interval=monthly&games=magic", ck)
	if rec.Code != 503 {
		t.Errorf("%d", rec.Code)
	}
}

// TestSuccessPageKeyLabelMatchesAccountPage covers item 20: success.html's
// key label must be required, like account.html's, since createKey rejects
// an empty label with 400.
func TestSuccessPageKeyLabelMatchesAccountPage(t *testing.T) {
	ts := newTestServer(t)
	_, ck, _ := ts.signIn(t, "ann@example.com")
	body := ts.do("GET", "/checkout/success", "", ck).Body.String()
	if strings.Contains(body, "(optional)") {
		t.Error("success page still marks the key label optional")
	}
	if !strings.Contains(body, `name="label" maxlength="64" placeholder="laptop, spreadsheet, prod" required`) {
		t.Errorf("success page's label input is not required:\n%s", body)
	}
}

func TestSuccessAndCancelPages(t *testing.T) {
	ts := newTestServer(t)
	a, ck, _ := ts.signIn(t, "ann@example.com")
	pending := cookieFor(ts, map[string][]string{"return_to": {"https://pokemon.mtgban.com/api-plans"}})
	rec := ts.do("GET", "/checkout/success", "", ck, pending)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "being set up") || !strings.Contains(body, `href="https://pokemon.mtgban.com/api-plans"`) {
		t.Fatalf("success empty: %d %s", rec.Code, body)
	}
	if c := cookieNamed(rec, session.PendingName); c == nil || c.MaxAge >= 0 {
		t.Error("pending cookie not cleared")
	}
	_, _ = ts.store.AddEntitlement(context.Background(), entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS"))
	rec = ts.do("GET", "/checkout/success", "", ck)
	if !strings.Contains(rec.Body.String(), "Base Access") || !strings.Contains(rec.Body.String(), `action="/account/keys"`) {
		t.Errorf("success with entitlement: %s", rec.Body.String())
	}
	if rec := ts.do("GET", "/checkout/success", ""); rec.Code != 302 {
		t.Errorf("anonymous success: %d", rec.Code)
	}
	if rec := ts.do("GET", "/checkout/cancel", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Nothing was charged") {
		t.Errorf("cancel: %d", rec.Code)
	}
}

func TestConfirmDisablesButtonWithoutBilling(t *testing.T) {
	ts := newTestServer(t)
	_, ck, _ := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", starterQuery, "", ck)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `class="btn" disabled>`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckoutErrorMessages(t *testing.T) {
	ve := &billing.ValidationError{Msg: `unknown package "nope"`}
	if got := checkoutError(ve); got != `That plan is not valid: unknown package "nope".` {
		t.Errorf("validation: %q", got)
	}
	if got := checkoutError(fmt.Errorf("checkout: %w", errors.New("stripe down"))); got != "Could not start checkout. Try again in a minute." {
		t.Errorf("wrapped stripe error: %q", got)
	}
}

func TestCheckoutChangeConfirm(t *testing.T) {
	ts := newTestServer(t)
	_, ck, _ := ts.signIn(t, "ann@example.com")
	const changeQuery = "/checkout?change=1&package=all_data&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	if rec := ts.do("GET", changeQuery, "", ck); rec.Code != 503 {
		t.Errorf("without stripe: %d", rec.Code)
	}
	f := ts.withStripe()
	if rec := ts.do("GET", changeQuery, "", ck); rec.Code != 400 || !strings.Contains(rec.Body.String(), "no active subscription") {
		t.Errorf("no entitlement: %d %s", rec.Code, rec.Body.String())
	}
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	_, _ = ts.store.AddEntitlement(context.Background(), entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS"))
	f.AddSub(t, "sub_1", "cus_test", stripe.SubscriptionStatusActive,
		billing.Plan{Package: "all_stores", Interval: "monthly", Games: []string{"magic"}}.Metadata(a.ID), ts.now.AddDate(0, 1, 0))
	rec := ts.do("GET", changeQuery, "", ck)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `action="/account/plan"`) || !strings.Contains(body, "(unchanged)") || !strings.Contains(body, "$799") {
		t.Fatalf("change confirm: %d %s", rec.Code, body)
	}
	if !strings.Contains(body, `By changing your plan you agree to the <a href="https://mtgban.com/api-terms">API Terms of Service</a>.`) {
		t.Errorf("change confirm lacks the terms line: %s", body)
	}
}

// Switching between a price plan and history says what stops.
func TestCheckoutChangeConfirmNamesTheSwitch(t *testing.T) {
	ts := newTestServer(t)
	ts.HistoryOnSale = true
	_, ck, _ := ts.signIn(t, "ann@example.com")
	f := ts.withStripe()
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	_, _ = ts.store.AddEntitlement(context.Background(), entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS"))
	f.AddSub(t, "sub_1", "cus_test", stripe.SubscriptionStatusActive,
		billing.Plan{Package: "all_stores", Interval: "monthly", Games: []string{"magic"}}.Metadata(a.ID), ts.now.AddDate(0, 1, 0))
	const changeQuery = "/checkout?change=1&package=history&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	rec := ts.do("GET", changeQuery, "", ck)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "History replaces your price plan") {
		t.Errorf("history change confirm lacks the switch note: %d\n%s", rec.Code, body)
	}

	// and the reverse, an account on history asking for all_stores
	f.AddSub(t, "sub_1", "cus_test", stripe.SubscriptionStatusActive,
		billing.Plan{Package: "history", Interval: "monthly", Games: []string{"magic"}}.Metadata(a.ID), ts.now.AddDate(0, 1, 0))
	const reverseQuery = "/checkout?change=1&package=all_stores&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	rec = ts.do("GET", reverseQuery, "", ck)
	body = rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "Your price plan replaces history") {
		t.Errorf("price change confirm lacks the switch note: %d\n%s", rec.Code, body)
	}
}

// With history off sale, neither the confirm page nor the POST sells it.
func TestCheckoutRefusesHistoryOffSale(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", "/checkout?package=history&games=magic", "", ck)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), historyOffSaleMsg) {
		t.Errorf("get: %d %s", rec.Code, rec.Body.String())
	}
	if pc := cookieNamed(rec, session.PendingName); pc == nil || pc.MaxAge >= 0 {
		t.Errorf("get did not clear the pending cookie: %+v", pc)
	}
	form := url.Values{"csrf": {csrf}, "package": {"history"}, "interval": {"monthly"}, "games": {"magic"}}
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), historyOffSaleMsg) {
		t.Errorf("post: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.do("POST", "/account/plan", form.Encode(), ck)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), historyOffSaleMsg) {
		t.Errorf("change: %d %s", rec.Code, rec.Body.String())
	}
	if f.Calls["CreateCheckoutSession"] != 0 || len(f.Sessions) != 0 {
		t.Errorf("checkout sessions: %d calls, %d sessions", f.Calls["CreateCheckoutSession"], len(f.Sessions))
	}
}

// With history on sale, its confirm page renders.
func TestCheckoutSellsHistoryOnSale(t *testing.T) {
	ts := newTestServer(t)
	ts.HistoryOnSale = true
	ts.withStripe()
	_, ck, _ := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", "/checkout?package=history&games=magic", "", ck)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Confirm your plan") {
		t.Errorf("confirm: %d %s", rec.Code, rec.Body.String())
	}
	if cookieNamed(rec, session.PendingName) == nil {
		t.Error("no pending cookie")
	}
}

// Moving to a package that cannot take a held add-on says the add-on ends.
func TestCheckoutChangeConfirmNamesTheEndingAddon(t *testing.T) {
	ts := newTestServer(t)
	ts.HistoryOnSale = true
	_, ck, _ := ts.signIn(t, "ann@example.com")
	f := ts.withStripe()
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	e := entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS")
	e.Modes = append(e.Modes, "newspaper")
	e.Addons = []string{"newspaper:1"}
	_, _ = ts.store.AddEntitlement(context.Background(), e)
	const historyQuery = "/checkout?change=1&package=history&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	addon, _ := ts.Catalog.Addon("newspaper")
	ending := "Your " + addon.Name + " add-on ends with the change."
	for _, c := range []struct {
		name   string
		addons []string
		want   bool
	}{
		{"holds newspaper", []string{"newspaper"}, true},
		{"holds none", nil, false},
	} {
		f.AddSub(t, "sub_1", "cus_test", stripe.SubscriptionStatusActive,
			billing.Plan{Package: "all_stores", Interval: "monthly", Games: []string{"magic"}, ModeAddons: c.addons}.Metadata(a.ID), ts.now.AddDate(0, 1, 0))
		rec := ts.do("GET", historyQuery, "", ck)
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, "History replaces your price plan") || strings.Contains(body, ending) != c.want {
			t.Errorf("%s: %d, want the add-on named %v\n%s", c.name, rec.Code, c.want, body)
		}
	}
}

// A change whose URL leaves out a held add-on the package could keep names
// it too, so a bookmarked or unforwarded link drops nothing in silence; the
// URL that carries it shows the row and no note.
func TestCheckoutChangeConfirmNamesTheLeftOutAddon(t *testing.T) {
	ts := newTestServer(t)
	_, ck, _ := ts.signIn(t, "ann@example.com")
	f := ts.withStripe()
	a, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	e := entitlementFor(a.ID, apiaccess.SourceStripe, "BASE_ACCESS")
	e.Modes = append(e.Modes, "newspaper")
	e.Addons = []string{"newspaper:1"}
	_, _ = ts.store.AddEntitlement(context.Background(), e)
	f.AddSub(t, "sub_1", "cus_test", stripe.SubscriptionStatusActive,
		billing.Plan{Package: "all_stores", Interval: "monthly", Games: []string{"magic"}, ModeAddons: []string{"newspaper"}}.Metadata(a.ID), ts.now.AddDate(0, 1, 0))
	addon, _ := ts.Catalog.Addon("newspaper")
	leftOut := "Your " + addon.Name + " add-on is left out of this selection and ends with the change."
	const changeQuery = "/checkout?change=1&package=all_stores&games=magic&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"
	rec := ts.do("GET", changeQuery, "", ck)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, leftOut) || strings.Contains(body, "<th>Add-ons</th>") {
		t.Errorf("without addons: %d, want the note and no row\n%s", rec.Code, body)
	}
	rec = ts.do("GET", changeQuery+"&addons=newspaper", "", ck)
	body = rec.Body.String()
	if rec.Code != 200 || strings.Contains(body, "add-on") || !strings.Contains(body, "<th>Add-ons</th>") {
		t.Errorf("with addons: %d, want the row and no note\n%s", rec.Code, body)
	}
}

// startInviteCheckout signs in, creates a quarterly invite, and posts a checkout with it.
func startInviteCheckout(t *testing.T, ts *testServer) (token string, ck, pending *http.Cookie) {
	t.Helper()
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	token, _, err := ts.store.CreateInvite(context.Background(), "quarterly", "ann@example.com", time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"quarterly"}, "games": {"magic"}, "stores": {"cardkingdom"}, "invite": {token}}
	rec := ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 303 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body.String())
	}
	return token, ck, cookieNamed(rec, session.PendingName)
}

func TestCancelKeepsInviteWhenSessionCompleted(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	token, ck, pending := startInviteCheckout(t, ts)
	// The customer paid in the Stripe tab, then hit the cancel URL anyway.
	f.SessionStatus[f.SessionIDs[0]] = stripe.CheckoutSessionStatusComplete
	if rec := ts.do("GET", "/checkout/cancel", "", ck, pending); rec.Code != 200 {
		t.Fatalf("cancel: %d", rec.Code)
	}
	if inv, _ := ts.store.InviteByToken(token); inv.UsedAt == nil {
		t.Error("invite released although the session completed")
	}
}

func TestCancelWithoutSessionIDKeepsInvite(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	token, ck, _ := startInviteCheckout(t, ts)
	// A pending cookie that names the invite but not the session cannot prove the session is dead.
	stale := cookieFor(ts, map[string][]string{"invite": {token}, "return_to": {"https://mtgban.com/api-plans"}})
	if rec := ts.do("GET", "/checkout/cancel", "", ck, stale); rec.Code != 200 {
		t.Fatalf("cancel: %d", rec.Code)
	}
	if inv, _ := ts.store.InviteByToken(token); inv.UsedAt == nil {
		t.Error("invite released without expiring its session")
	}
}

func TestCheckoutConfirmNamesBundledAndPickedStores(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	_, ck, _ := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", starterQuery, "", ck)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "TCGplayer, Card Kingdom, Star City Games") {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckoutRejectsAStoreTheSitesDoNotSell(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	const want = "Store trollandtoad is not available for the games you picked."
	rec := ts.do("GET", "/checkout?package=starter&interval=monthly&games=magic&stores=trollandtoad", "", ck)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("get: %d %s", rec.Code, rec.Body.String())
	}
	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"monthly"}, "games": {"magic"}, "stores": {"trollandtoad"}}
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), want) || len(f.Sessions) != 0 {
		t.Errorf("post: %d %d %s", rec.Code, len(f.Sessions), rec.Body.String())
	}
}

func TestCheckoutWithTheSiteDownAsksToTryAgain(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	a, ck, csrf := ts.signIn(t, "ann@example.com")
	ts.stores.Fail = errors.New("connection refused")
	rec := ts.do("GET", starterQuery, "", ck)
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), storesUnavailableMsg) {
		t.Errorf("get: %d %s", rec.Code, rec.Body.String())
	}
	form := url.Values{"csrf": {csrf}, "package": {"starter"}, "interval": {"monthly"}, "games": {"magic"}, "stores": {"cardkingdom"}}
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), storesUnavailableMsg) {
		t.Errorf("post: %d %s", rec.Code, rec.Body.String())
	}
	ents, _ := ts.store.ListEntitlements(context.Background(), a.ID)
	got, _ := ts.store.GetAccountByEmail(context.Background(), "ann@example.com")
	if len(f.Sessions) != 0 || len(ents) != 0 || got.StripeCustomerID != "" {
		t.Errorf("checkouts %d entitlements %d customer %q", len(f.Sessions), len(ents), got.StripeCustomerID)
	}
}

// newspaperQuery is the configurator's all_stores plan with the newspaper add-on.
const newspaperQuery = "/checkout?package=all_stores&interval=monthly&games=magic&addons=newspaper&return_to=https%3A%2F%2Fmtgban.com%2Fapi-plans"

// newspaperTotal is what newspaperQuery's plan bills a month, as the confirm page writes it.
func newspaperTotal(t *testing.T, ts *testServer) string {
	t.Helper()
	pkg, _ := ts.Catalog.Package("all_stores")
	addon, ok := ts.Catalog.Addon("newspaper")
	if !ok {
		t.Fatal("no newspaper add-on in the catalog")
	}
	return billing.Dollars(pkg.Monthly + addon.Monthly)
}

func TestCheckoutConfirmShowsTheModeAddon(t *testing.T) {
	ts := newTestServer(t)
	ts.withStripe()
	_, ck, _ := ts.signIn(t, "ann@example.com")
	rec := ts.do("GET", newspaperQuery, "", ck)
	body := rec.Body.String()
	addon, _ := ts.Catalog.Addon("newspaper")
	row := "<tr><th>Add-ons</th><td>Newspaper reports (" + billing.Dollars(addon.Monthly) + "/month)</td></tr>"
	if rec.Code != 200 || !strings.Contains(body, row) || !strings.Contains(body, newspaperTotal(t, ts)+" every month") ||
		!strings.Contains(body, `name="addons" value="newspaper"`) {
		t.Fatalf("confirm: %d %s", rec.Code, body)
	}
	pv, err := ts.Sessions.Open(cookieNamed(rec, session.PendingName).Value, session.PurposePending)
	if err != nil || pv.Get("addons") != "newspaper" {
		t.Errorf("pending %v %v", pv, err)
	}
	// A plan without the add-on shows no row.
	if body := ts.do("GET", "/checkout?package=all_data&interval=monthly&games=magic", "", ck).Body.String(); strings.Contains(body, "Add-ons") {
		t.Errorf("row without the add-on: %s", body)
	}
	// An add-on the package cannot carry is refused in words.
	rec = ts.do("GET", "/checkout?package=all_data&interval=monthly&games=magic&addons=extra_game", "", ck)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "cannot be picked on its own") {
		t.Errorf("counted add-on: %d %s", rec.Code, rec.Body.String())
	}
}

// The add-on survives sign-in in the pending cookie and reaches Stripe.
func TestCheckoutCarriesTheModeAddonThroughSignIn(t *testing.T) {
	ts := newTestServer(t)
	f := ts.withStripe()
	rec := ts.do("GET", newspaperQuery, "")
	pending := cookieNamed(rec, session.PendingName)
	if rec.Code != 200 || pending == nil {
		t.Fatalf("signed out: %d", rec.Code)
	}
	_, ck, csrf := ts.signIn(t, "ann@example.com")
	rec = ts.do("GET", "/checkout", "", ck, pending)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Newspaper reports") || !strings.Contains(rec.Body.String(), newspaperTotal(t, ts)) {
		t.Fatalf("after sign-in: %d %s", rec.Code, rec.Body.String())
	}
	form := url.Values{"csrf": {csrf}, "package": {"all_stores"}, "interval": {"monthly"}, "games": {"magic"}, "stores": {""}, "addons": {"newspaper"}, "return_to": {"https://mtgban.com/api-plans"}}
	rec = ts.do("POST", "/checkout", form.Encode(), ck)
	if rec.Code != 303 || len(f.Sessions) != 1 || f.Sessions[0].SubscriptionData.Metadata["addons"] != "newspaper" || len(f.Sessions[0].LineItems) != 2 {
		t.Fatalf("post: %d sessions %d", rec.Code, len(f.Sessions))
	}
	pv, err := ts.Sessions.Open(cookieNamed(rec, session.PendingName).Value, session.PurposePending)
	if err != nil || pv.Get("addons") != "newspaper" {
		t.Errorf("pending after post %v %v", pv, err)
	}
}
