package payment

import (
	"fmt"
	"time"

	"{{.ModulePath}}/internal/service"
)

const dodoAccountKey = "workspace_id"

func (p *DodoProvider) CreateCheckoutURL(workspaceID, workspaceSlug, planID, interval, customerEmail, customerName string) (string, error) {
	productID := p.getDodoProductID(planID, interval)
	if productID == "" {
		return "", fmt.Errorf("no product configured for plan: %s (%s)", planID, interval)
	}

	// Dodo Payments checkout sessions expire after 24 hours.
	expiresAt := time.Now().Add(24 * time.Hour)
	// Keep the workspace deletion lock through webhook retries.
	pendingUntil := expiresAt.Add(checkoutWebhookGrace)
	checkoutURL, attemptID, reused, err := p.subscriptionService.BeginCheckout(workspaceID, p.Name(), planID, interval, expiresAt, pendingUntil)
	if err != nil || reused {
		return checkoutURL, err
	}

	metadata := map[string]string{
		dodoAccountKey:        workspaceID,
		"checkout_attempt_id": attemptID,
	}
	returnURL := fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug)
	checkoutURL, status, err := p.createCheckout(productID, returnURL, customerEmail, customerName, metadata)
	if err != nil {
		if status >= 400 && status < 500 {
			p.subscriptionService.RejectCheckout(workspaceID, attemptID)
		}
		return "", err
	}
	if err := p.subscriptionService.FinishCheckout(workspaceID, attemptID, checkoutURL, expiresAt, pendingUntil); err != nil {
		return "", err
	}
	return checkoutURL, nil
}

func (p *DodoProvider) BillingManagementURL(workspaceID, workspaceSlug string) (string, error) {
	return p.customerPortalURL(workspaceID, fmt.Sprintf("%s/app/%s/billing", p.cfg.AppURL, workspaceSlug))
}

func (p *DodoProvider) syncSubscription(remote service.ProviderSubscription, eventID string) error {
	return p.subscriptionService.SyncProviderSubscription(p.Name(), remote, eventID)
}
