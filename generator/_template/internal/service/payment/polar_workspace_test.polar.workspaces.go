package payment

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/polarsource/polar-go/models/components"
	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
)

func TestPolarMapsProviderStatuses(t *testing.T) {
	provider := &PolarProvider{}
	tests := map[components.SubscriptionStatus]string{
		"active": model.SubscriptionStatusActive, "trialing": model.SubscriptionStatusTrialing,
		"past_due": model.SubscriptionStatusPastDue, "incomplete": model.SubscriptionStatusIncomplete,
		"unpaid": model.SubscriptionStatusInactive, "incomplete_expired": model.SubscriptionStatusInactive,
	}
	for input, want := range tests {
		if got := provider.mapPolarStatus(input); got != want {
			t.Fatalf("mapPolarStatus(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPolarRejectsInvalidWebhookSignature(t *testing.T) {
	provider := &PolarProvider{cfg: &config.Config{PolarWebhookSecret: "webhook-secret"}}
	headers := http.Header{
		"webhook-id": {"event"}, "webhook-timestamp": {"0"}, "webhook-signature": {"invalid"},
	}
	err := provider.HandleWebhook([]byte(`{"type":"subscription.created","data":{}}`), headers)
	if err == nil || !strings.Contains(err.Error(), "invalid webhook signature") {
		t.Fatalf("HandleWebhook() error = %v, want signature verification error", err)
	}
}

func TestPolarSubscriptionMapsToLocalState(t *testing.T) {
	provider := &PolarProvider{cfg: &config.Config{PolarProductIDProYearly: "product_pro_yearly"}}
	periodEnd := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	remote := provider.providerSubscription(&components.Subscription{
		ID: "sub_1", Status: components.SubscriptionStatusTrialing, CustomerID: "customer_1",
		ProductID: "product_pro_yearly", Amount: 19000, Currency: "usd", CurrentPeriodEnd: &periodEnd,
		Metadata: map[string]components.Metadata{"workspace_id": components.CreateMetadataStr("account-1")},
	})
	if remote.ID != "sub_1" || remote.CustomerID != "customer_1" || remote.AccountID != "account-1" ||
		remote.PlanID != model.SubscriptionPlanPro || remote.Interval != model.SubscriptionIntervalYearly ||
		remote.Status != model.SubscriptionStatusTrialing || remote.Amount != 19000 || remote.Currency != "usd" ||
		remote.CurrentPeriodEnd == nil || !remote.CurrentPeriodEnd.Equal(periodEnd) || remote.Ended {
		t.Fatalf("providerSubscription() = %#v", remote)
	}
}

func TestPolarEndedSubscriptionEndsAccess(t *testing.T) {
	provider := &PolarProvider{cfg: &config.Config{}}
	endedAt := time.Now()
	remote := provider.providerSubscription(&components.Subscription{ID: "sub_1", Status: components.SubscriptionStatusCanceled, EndedAt: &endedAt})
	if !remote.Ended {
		t.Fatalf("ended subscription = %#v, want ended", remote)
	}
}
