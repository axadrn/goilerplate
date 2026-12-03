package payment

import (
	"fmt"

	"{{.ModulePath}}/internal/service"
)

const dodoAccountKey = "user_id"

func (p *DodoProvider) CreateCheckoutURL(userID, planID, interval, customerEmail, customerName string) (string, error) {
	productID := p.getDodoProductID(planID, interval)
	if productID == "" {
		return "", fmt.Errorf("no product configured for plan: %s (%s)", planID, interval)
	}
	metadata := map[string]string{dodoAccountKey: userID}
	checkoutURL, _, err := p.createCheckout(productID, p.cfg.AppURL+"/app/billing", customerEmail, customerName, metadata)
	return checkoutURL, err
}

func (p *DodoProvider) CustomerPortalURL(userID string) (string, error) {
	return p.customerPortalURL(userID, p.cfg.AppURL+"/app/billing")
}

func (p *DodoProvider) syncSubscription(remote service.ProviderSubscription, _ string) error {
	return p.subscriptionService.SyncProviderSubscription(p.Name(), remote)
}
