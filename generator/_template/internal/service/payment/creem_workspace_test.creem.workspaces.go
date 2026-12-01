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

func newCreemTestProvider(t *testing.T) (*CreemProvider, *service.SubscriptionService, testutil.UserFixture) {
	t.Helper()
	database := testutil.NewDatabase(t)
	fixture := testutil.SeedUser(t, database, testutil.UserOptions{ID: "creem-workspace"})
	subscriptions := service.NewSubscriptionService(repository.NewSubscriptionRepository(database), repository.NewAdminRepository(database))
	provider := NewCreemProvider(&config.Config{
		AppURL:                         "https://app.example.com",
		CreemAPIKey:                    "creem_test_key",
		CreemWebhookSecret:             "webhook-secret",
		CreemSandboxMode:               true,
		CreemProductIDProMonthly:       "prod_pro_monthly",
		CreemProductIDEnterpriseYearly: "prod_enterprise_yearly",
	}, subscriptions)
	return provider, subscriptions, fixture
}

func sendCreemWebhook(t *testing.T, provider *CreemProvider, eventType string, object any) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"id": "evt_" + eventType, "eventType": eventType, "object": object})
	mac := hmac.New(sha256.New, []byte(provider.cfg.CreemWebhookSecret))
	mac.Write(payload)
	headers := http.Header{"Creem-Signature": {hex.EncodeToString(mac.Sum(nil))}}
	if err := provider.HandleWebhook(payload, headers); err != nil {
		t.Fatalf("HandleWebhook(%s) error = %v", eventType, err)
	}
}

func creemCheckoutCompleted(workspaceID string) map[string]any {
	return map[string]any{
		"customer": map[string]string{"id": "cust_1"},
		"order":    map[string]any{"amount": 1000, "currency": "EUR"},
		"metadata": map[string]string{"workspace_id": workspaceID},
		"subscription": map[string]any{
			"id": "sub_1", "status": "active", "customer": "cust_1", "product": "prod_pro_monthly",
			"current_period_end_date": "2030-01-01T00:00:00Z",
		},
	}
}

func TestCreemMapsProviderStatuses(t *testing.T) {
	provider := &CreemProvider{}
	tests := map[string]string{
		"active": model.SubscriptionStatusActive, "trialing": model.SubscriptionStatusTrialing,
		"past_due": model.SubscriptionStatusPastDue, "unpaid": model.SubscriptionStatusPastDue,
		"scheduled_cancel": model.SubscriptionStatusCancelled, "paused": model.SubscriptionStatusInactive,
		"canceled": model.SubscriptionStatusInactive,
	}
	for input, want := range tests {
		if got := provider.mapCreemStatus(input); got != want {
			t.Fatalf("mapCreemStatus(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCreemRejectsInvalidWebhookSignature(t *testing.T) {
	provider := &CreemProvider{cfg: &config.Config{CreemWebhookSecret: "webhook-secret"}}
	headers := http.Header{"Creem-Signature": {"invalid"}}
	err := provider.HandleWebhook([]byte(`{"eventType":"checkout.completed","object":{}}`), headers)
	if err == nil || !strings.Contains(err.Error(), "invalid webhook signature") {
		t.Fatalf("HandleWebhook() error = %v, want signature verification error", err)
	}
}

func TestCreemCheckoutIsReusedForTheWorkspace(t *testing.T) {
	provider, _, fixture := newCreemTestProvider(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body struct {
			ProductID string            `json:"product_id"`
			RequestID string            `json:"request_id"`
			Metadata  map[string]string `json:"metadata"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/checkouts" || r.Header.Get("x-api-key") != "creem_test_key" ||
			body.ProductID != "prod_pro_monthly" || body.RequestID == "" || body.Metadata["workspace_id"] != fixture.Workspace.ID {
			t.Errorf("checkout request = %s %#v", r.URL.Path, body)
		}
		w.Write([]byte(`{"id":"ch_1","checkout_url":"https://checkout.creem.io/ch_1"}`))
	}))
	defer server.Close()
	provider.baseURL = server.URL

	for range 2 {
		url, err := provider.CreateCheckoutURL(fixture.Workspace.ID, fixture.Workspace.Slug, model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly, fixture.User.Email, fixture.User.Name)
		if err != nil || url != "https://checkout.creem.io/ch_1" {
			t.Fatalf("CreateCheckoutURL() = %q, %v", url, err)
		}
	}
	if requests != 1 {
		t.Fatalf("Creem received %d checkout requests, want 1", requests)
	}
}

func TestCreemCheckoutBindsSubscriptionToWorkspace(t *testing.T) {
	provider, subscriptions, fixture := newCreemTestProvider(t)

	sendCreemWebhook(t, provider, "checkout.completed", creemCheckoutCompleted(fixture.Workspace.ID))

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.Provider != model.ProviderCreem || sub.PlanID != model.SubscriptionPlanPro || stringValue(sub.Interval) != model.SubscriptionIntervalMonthly ||
		stringValue(sub.ProviderCustomerID) != "cust_1" || stringValue(sub.ProviderSubscriptionID) != "sub_1" ||
		sub.Amount == nil || *sub.Amount != 1000 || sub.Currency != "eur" || !sub.IsActive() {
		t.Fatalf("workspace subscription = %#v", sub)
	}
}

func TestCreemPlanChangeUpdatesPlanAndInterval(t *testing.T) {
	provider, subscriptions, fixture := newCreemTestProvider(t)
	sendCreemWebhook(t, provider, "checkout.completed", creemCheckoutCompleted(fixture.Workspace.ID))

	sendCreemWebhook(t, provider, "subscription.update", map[string]any{
		"id": "sub_1", "status": "active", "product": map[string]string{"id": "prod_pro_monthly"},
		"items": []map[string]string{{"product_id": "prod_enterprise_yearly"}},
	})

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.PlanID != model.SubscriptionPlanEnterprise || stringValue(sub.Interval) != model.SubscriptionIntervalYearly {
		t.Fatalf("updated subscription = %#v", sub)
	}
}

func TestCreemCancellationEndsPaidAccess(t *testing.T) {
	provider, subscriptions, fixture := newCreemTestProvider(t)
	sendCreemWebhook(t, provider, "checkout.completed", creemCheckoutCompleted(fixture.Workspace.ID))

	sendCreemWebhook(t, provider, "subscription.canceled", map[string]any{"id": "sub_1", "status": "canceled"})

	sub, err := subscriptions.Subscription(fixture.Workspace.ID)
	if err != nil {
		t.Fatalf("Subscription() error = %v", err)
	}
	if sub.HasProviderSubscription() || sub.Status != model.SubscriptionStatusInactive {
		t.Fatalf("canceled subscription = %#v", sub)
	}
}

func TestCreemBillingManagementOpensCustomerPortal(t *testing.T) {
	provider, _, fixture := newCreemTestProvider(t)
	sendCreemWebhook(t, provider, "checkout.completed", creemCheckoutCompleted(fixture.Workspace.ID))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/customers/billing" || body["customer_id"] != "cust_1" {
			t.Errorf("portal request = %s %#v", r.URL.Path, body)
		}
		w.Write([]byte(`{"customer_portal_link":"https://creem.io/my-orders/login/token"}`))
	}))
	defer server.Close()
	provider.baseURL = server.URL

	url, err := provider.BillingManagementURL(fixture.Workspace.ID, fixture.Workspace.Slug)
	if err != nil || url != "https://creem.io/my-orders/login/token" {
		t.Fatalf("BillingManagementURL() = %q, %v", url, err)
	}
}
