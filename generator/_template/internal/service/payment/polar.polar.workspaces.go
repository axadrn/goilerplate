package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	polargo "github.com/polarsource/polar-go"
	"github.com/polarsource/polar-go/models/apierrors"
	"github.com/polarsource/polar-go/models/components"
	"github.com/polarsource/polar-go/models/operations"
	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	"{{.ModulePath}}/internal/config"
	"{{.ModulePath}}/internal/model"
	"{{.ModulePath}}/internal/service"
)

type PolarProvider struct {
	cfg                 *config.Config
	subscriptionService *service.SubscriptionService
	client              *polargo.Polar
}

func NewPolarProvider(cfg *config.Config, subscriptionService *service.SubscriptionService) *PolarProvider {
	var serverOption polargo.SDKOption
	if cfg.PolarSandboxMode {
		serverOption = polargo.WithServer(polargo.ServerSandbox)
		slog.Info("polar using sandbox mode", "app_env", cfg.AppEnv)
	} else {
		serverOption = polargo.WithServer(polargo.ServerProduction)
		slog.Info("polar using production mode", "app_env", cfg.AppEnv)
	}

	client := polargo.New(
		polargo.WithSecurity(cfg.PolarAPIKey),
		serverOption,
	)

	return &PolarProvider{
		cfg:                 cfg,
		subscriptionService: subscriptionService,
		client:              client,
	}
}

func (p *PolarProvider) Name() string {
	return model.ProviderPolar
}

func (p *PolarProvider) CreateCheckoutURL(workspaceID, workspaceSlug, planID, interval, customerEmail, customerName string) (string, error) {
	ctx := context.Background()

	sub, err := p.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	productID := p.getPolarProductID(planID, interval)
	if productID == "" {
		return "", fmt.Errorf("no product configured for plan: %s (%s)", planID, interval)
	}
	checkoutExpiresAt := time.Now().Add(48 * time.Hour)
	checkoutURL, attemptID, reused, err := p.subscriptionService.BeginCheckout(workspaceID, p.Name(), planID, interval, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace))
	if err != nil {
		return "", err
	}
	if reused {
		return checkoutURL, nil
	}

	successURL := fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug)
	returnURL := fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug)

	metadata := map[string]components.CheckoutCreateMetadata{
		"workspace_id":        components.CreateCheckoutCreateMetadataStr(workspaceID),
		"subscription_id":     components.CreateCheckoutCreateMetadataStr(sub.ID),
		"plan_id":             components.CreateCheckoutCreateMetadataStr(planID),
		"checkout_attempt_id": components.CreateCheckoutCreateMetadataStr(attemptID),
	}

	res, err := p.client.Checkouts.Create(ctx, components.CheckoutCreate{
		Products:           []string{productID},
		SuccessURL:         polargo.String(successURL),
		ReturnURL:          polargo.String(returnURL),
		ExternalCustomerID: polargo.String(workspaceID),
		CustomerEmail:      polargo.String(customerEmail),
		CustomerName:       polargo.String(customerName),
		AllowDiscountCodes: polargo.Bool(true),
		Metadata:           metadata,
	})

	if err != nil {
		var apiError *apierrors.APIError
		var validationError *apierrors.HTTPValidationError
		if (errors.As(err, &apiError) && apiError.StatusCode >= 400 && apiError.StatusCode < 500) || errors.As(err, &validationError) {
			p.subscriptionService.RejectCheckout(workspaceID, attemptID)
		}
		return "", fmt.Errorf("failed to create checkout: %w", err)
	}

	if res == nil || res.Checkout == nil {
		return "", fmt.Errorf("checkout response is nil")
	}
	if res.Checkout.URL == "" {
		return "", fmt.Errorf("checkout response has no URL")
	}
	if !res.Checkout.ExpiresAt.IsZero() {
		checkoutExpiresAt = res.Checkout.ExpiresAt
	}
	if err := p.subscriptionService.FinishCheckout(workspaceID, attemptID, res.Checkout.URL, checkoutExpiresAt, checkoutExpiresAt.Add(checkoutWebhookGrace)); err != nil {
		return "", err
	}
	slog.Info("polar checkout created", "workspace_id", workspaceID, "plan_id", planID, "checkout_id", res.Checkout.ID)
	return res.Checkout.URL, nil
}

func (p *PolarProvider) BillingManagementURL(workspaceID, workspaceSlug string) (string, error) {
	ctx := context.Background()

	sub, err := p.subscriptionService.Subscription(workspaceID)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription: %w", err)
	}

	if sub.ProviderCustomerID == nil || *sub.ProviderCustomerID == "" {
		return "", fmt.Errorf("no customer portal available for free subscriptions")
	}

	returnURL := fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug)

	sessionCreate := operations.CreateCustomerSessionsCreateCustomerSessionCreateCustomerSessionCustomerIDCreate(
		components.CustomerSessionCustomerIDCreate{
			CustomerID: *sub.ProviderCustomerID,
			ReturnURL:  polargo.String(returnURL),
		},
	)
	res, err := p.client.CustomerSessions.Create(ctx, sessionCreate)

	if err != nil {
		return "", fmt.Errorf("failed to create customer portal session: %w", err)
	}

	if res == nil || res.CustomerSession == nil {
		return "", fmt.Errorf("customer portal response is nil")
	}

	slog.Info("polar customer portal session created", "workspace_id", workspaceID)
	return res.CustomerSession.CustomerPortalURL, nil
}

func (p *PolarProvider) HandleWebhook(payload []byte, headers http.Header) error {
	webhookID := headers.Get("webhook-id")
	timestamp := headers.Get("webhook-timestamp")
	signature := headers.Get("webhook-signature")

	if p.cfg.PolarWebhookSecret == "" {
		slog.Warn("polar no webhook secret configured, skipping signature verification")
	} else {
		wh, err := standardwebhooks.NewWebhookRaw([]byte(p.cfg.PolarWebhookSecret))
		if err != nil {
			return fmt.Errorf("failed to create webhook verifier: %w", err)
		}

		httpHeaders := http.Header{}
		httpHeaders.Set("webhook-id", webhookID)
		httpHeaders.Set("webhook-timestamp", timestamp)
		httpHeaders.Set("webhook-signature", signature)

		err = wh.Verify(payload, httpHeaders)
		if err != nil {
			return fmt.Errorf("invalid webhook signature: %w", err)
		}
	}

	var event struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}

	err := json.Unmarshal(payload, &event)
	if err != nil {
		return fmt.Errorf("failed to parse webhook: %w", err)
	}

	slog.Info("polar webhook received", "event_type", event.Type)

	// The webhook only says which subscription changed. Its current state comes from Polar.
	if !strings.HasPrefix(event.Type, "subscription.") {
		return nil
	}
	var subscription struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(event.Data, &subscription); err != nil {
		return fmt.Errorf("failed to parse subscription: %w", err)
	}

	res, err := p.client.Subscriptions.Get(context.Background(), subscription.ID)
	if err != nil {
		return fmt.Errorf("failed to get polar subscription: %w", err)
	}
	if res == nil || res.Subscription == nil {
		return fmt.Errorf("polar subscription response is empty")
	}
	return p.subscriptionService.SyncProviderSubscription(p.Name(), p.providerSubscription(res.Subscription), webhookID)
}

func (p *PolarProvider) providerSubscription(subscription *components.Subscription) service.ProviderSubscription {
	remote := service.ProviderSubscription{
		ID:               subscription.ID,
		CustomerID:       subscription.CustomerID,
		Status:           p.mapPolarStatus(subscription.Status),
		CurrentPeriodEnd: subscription.CurrentPeriodEnd,
		Amount:           int(subscription.Amount),
		Currency:         subscription.Currency,
		Ended:            subscription.EndedAt != nil,
	}
	if account, ok := subscription.Metadata["workspace_id"]; ok && account.Str != nil {
		remote.AccountID = *account.Str
	}
	if subscription.CancelAtPeriodEnd {
		remote.Status = model.SubscriptionStatusCancelled
	}
	remote.PlanID, remote.Interval = p.getLocalPlan(subscription.ProductID)
	return remote
}

func (p *PolarProvider) mapPolarStatus(status components.SubscriptionStatus) string {
	switch status {
	case components.SubscriptionStatusActive:
		return model.SubscriptionStatusActive
	case components.SubscriptionStatusTrialing:
		return model.SubscriptionStatusTrialing
	case components.SubscriptionStatusPastDue:
		return model.SubscriptionStatusPastDue
	case components.SubscriptionStatusIncomplete:
		return model.SubscriptionStatusIncomplete
	default:
		return model.SubscriptionStatusInactive
	}
}

func (p *PolarProvider) getPolarProductID(planID, interval string) string {
	switch {
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalMonthly:
		return p.cfg.PolarProductIDProMonthly
	case planID == model.SubscriptionPlanPro && interval == model.SubscriptionIntervalYearly:
		return p.cfg.PolarProductIDProYearly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalMonthly:
		return p.cfg.PolarProductIDEnterpriseMonthly
	case planID == model.SubscriptionPlanEnterprise && interval == model.SubscriptionIntervalYearly:
		return p.cfg.PolarProductIDEnterpriseYearly
	default:
		return ""
	}
}

// getLocalPlan maps a Polar product to its plan and interval. Each plan and interval is its own Polar product.
func (p *PolarProvider) getLocalPlan(productID string) (planID, interval string) {
	switch productID {
	case "":
		return "", ""
	case p.cfg.PolarProductIDProMonthly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalMonthly
	case p.cfg.PolarProductIDProYearly:
		return model.SubscriptionPlanPro, model.SubscriptionIntervalYearly
	case p.cfg.PolarProductIDEnterpriseMonthly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalMonthly
	case p.cfg.PolarProductIDEnterpriseYearly:
		return model.SubscriptionPlanEnterprise, model.SubscriptionIntervalYearly
	default:
		return "", ""
	}
}
