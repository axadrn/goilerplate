package payment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/repository"
	"{{.ModulePath}}/internal/service"
	"{{.ModulePath}}/internal/testutil"
)

// fakeCreem plays the Creem API. Subscription is what GET /v1/subscriptions returns.
type fakeCreem struct {
	Subscription map[string]any
	Checkouts    int
}

func newCreemTest(t *testing.T) (*CreemProvider, *service.SubscriptionService, testutil.UserFixture, *fakeCreem) {
	t.Helper()
	database := testutil.NewDatabase(t)
	fixture := testutil.SeedUser(t, database, testutil.UserOptions{ID: "creem-workspace_id"})
	subscriptions := service.NewSubscriptionService(repository.NewSubscriptionRepository(database), repository.NewAdminRepository(database))
	provider := NewCreemProvider(&config.Config{
		AppURL:                         "https://app.example.com",
		CreemAPIKey:                    "creem_test_key",
		CreemWebhookSecret:             "webhook-secret",
		CreemSandboxMode:               true,
		CreemProductIDProMonthly:       "prod_pro_monthly",
		CreemProductIDEnterpriseYearly: "prod_enterprise_yearly",
	}, subscriptions)

	api := &fakeCreem{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "creem_test_key" {
			t.Errorf("%s %s without API key", r.Method, r.URL.Path)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/checkouts":
			api.Checkouts++
			json.NewEncoder(w).Encode(map[string]string{"id": "ch_1", "checkout_url": "https://checkout.creem.io/ch_1"})
		case "GET /v1/subscriptions":
			if r.URL.Query().Get("subscription_id") != api.Subscription["id"] {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(api.Subscription)
		case "POST /v1/customers/billing":
			json.NewEncoder(w).Encode(map[string]string{"customer_portal_link": "https://creem.io/my-orders/login/token"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	provider.baseURL = server.URL
	return provider, subscriptions, fixture, api
}

func creemSubscriptionState(status, productID string) map[string]any {
	return map[string]any{
		"id": "sub_1", "status": status, "customer": map[string]string{"id": "cust_1"},
		"product":                 map[string]any{"id": productID, "price": 1000, "currency": "EUR"},
		"current_period_end_date": "2030-01-01T00:00:00Z",
	}
}

func sendCreemWebhook(t *testing.T, provider *CreemProvider, eventType string, object any) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"id": "evt_" + eventType, "eventType": eventType, "object": object})
	mac := hmac.New(sha256.New, []byte(provider.cfg.CreemWebhookSecret))
	mac.Write(payload)
	if err := provider.HandleWebhook(payload, http.Header{"Creem-Signature": {hex.EncodeToString(mac.Sum(nil))}}); err != nil {
		t.Fatalf("HandleWebhook(%s) error = %v", eventType, err)
	}
}

func completeCreemCheckout(t *testing.T, provider *CreemProvider, accountID string) {
	t.Helper()
	sendCreemWebhook(t, provider, "checkout.completed", map[string]any{
		"subscription": map[string]string{"id": "sub_1"},
		"metadata":     map[string]string{"workspace_id": accountID},
	})
}

func TestCreemMapsProviderStatuses(t *testing.T) {
	provider := &CreemProvider{}
	tests := map[string]string{
		"active": model.SubscriptionStatusActive, "trialing": model.SubscriptionStatusTrialing,
		"past_due": model.SubscriptionStatusPastDue, "unpaid": model.SubscriptionStatusPastDue,
		"scheduled_cancel": model.SubscriptionStatusCancelled, "paused": model.SubscriptionStatusInactive,
	}
	for input, want := range tests {
		if got := provider.mapCreemStatus(input); got != want {
			t.Fatalf("mapCreemStatus(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCreemRejectsInvalidWebhookSignature(t *testing.T) {
	provider := &CreemProvider{cfg: &config.Config{CreemWebhookSecret: "webhook-secret"}}
	err := provider.HandleWebhook([]byte(`{"eventType":"checkout.completed","object":{}}`), http.Header{"Creem-Signature": {"invalid"}})
	if err == nil || !strings.Contains(err.Error(), "invalid webhook signature") {
		t.Fatalf("HandleWebhook() error = %v, want signature verification error", err)
	}
}

func TestCreemCheckoutLinksSubscriptionToAccount(t *testing.T) {
	provider, subscriptions, fixture, api := newCreemTest(t)
	api.Subscription = creemSubscriptionState("active", "prod_pro_monthly")

	completeCreemCheckout(t, provider, fixture.Workspace.ID)

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.Provider != model.ProviderCreem || sub.PlanID != model.SubscriptionPlanPro || stringValue(sub.Interval) != model.SubscriptionIntervalMonthly ||
		stringValue(sub.ProviderCustomerID) != "cust_1" || stringValue(sub.ProviderSubscriptionID) != "sub_1" ||
		sub.Amount == nil || *sub.Amount != 1000 || sub.Currency != "eur" || !sub.IsActive() {
		t.Fatalf("subscription = %#v", sub)
	}
}

func TestCreemPlanChangeUpdatesPlanAndInterval(t *testing.T) {
	provider, subscriptions, fixture, api := newCreemTest(t)
	api.Subscription = creemSubscriptionState("active", "prod_pro_monthly")
	completeCreemCheckout(t, provider, fixture.Workspace.ID)

	api.Subscription["items"] = []map[string]string{{"product_id": "prod_enterprise_yearly"}}
	sendCreemWebhook(t, provider, "subscription.update", map[string]any{"id": "sub_1"})

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.PlanID != model.SubscriptionPlanEnterprise || stringValue(sub.Interval) != model.SubscriptionIntervalYearly {
		t.Fatalf("updated subscription = %#v", sub)
	}
}

func TestCreemLateCheckoutEventCannotRestoreCanceledAccess(t *testing.T) {
	provider, subscriptions, fixture, api := newCreemTest(t)
	api.Subscription = creemSubscriptionState("active", "prod_pro_monthly")
	completeCreemCheckout(t, provider, fixture.Workspace.ID)

	api.Subscription["status"] = "canceled"
	sendCreemWebhook(t, provider, "subscription.canceled", map[string]any{"id": "sub_1"})
	// Creem retries the checkout event after the cancellation.
	completeCreemCheckout(t, provider, fixture.Workspace.ID)

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.HasProviderSubscription() || sub.IsActive() {
		t.Fatalf("canceled subscription = %#v", sub)
	}
}

func TestCreemCheckoutIsReusedForTheWorkspace(t *testing.T) {
	provider, _, fixture, api := newCreemTest(t)

	for range 2 {
		url, err := provider.CreateCheckoutURL(fixture.Workspace.ID, fixture.Workspace.Slug, model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly, fixture.User.Email, fixture.User.Name)
		if err != nil || url != "https://checkout.creem.io/ch_1" {
			t.Fatalf("CreateCheckoutURL() = %q, %v", url, err)
		}
	}
	if api.Checkouts != 1 {
		t.Fatalf("Creem received %d checkout requests, want 1", api.Checkouts)
	}
}

func TestCreemBillingManagementOpensCustomerPortal(t *testing.T) {
	provider, _, fixture, api := newCreemTest(t)
	api.Subscription = creemSubscriptionState("active", "prod_pro_monthly")
	completeCreemCheckout(t, provider, fixture.Workspace.ID)

	url, err := provider.BillingManagementURL(fixture.Workspace.ID, fixture.Workspace.Slug)
	if err != nil || url != "https://creem.io/my-orders/login/token" {
		t.Fatalf("BillingManagementURL() = %q, %v", url, err)
	}
}
