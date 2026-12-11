package mailer

import (
	"context"
	"fmt"
	"net/url"

	"github.com/resend/resend-go/v2"
)

type ResendMailer struct {
	apiClient *resend.Client
	client    resendEmailSender
	fromEmail string
}

type resendEmailSender interface {
	SendWithContext(ctx context.Context, params *resend.SendEmailRequest) (*resend.SendEmailResponse, error)
}

func NewResendMailer(apiKey, fromEmail, baseURL string) (*ResendMailer, error) {
	client := resend.NewClient(apiKey)
	if baseURL != "" {
		endpoint, err := url.Parse(baseURL)
		if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return nil, fmt.Errorf("RESEND_BASE_URL must be an absolute HTTP or HTTPS URL")
		}
		client.BaseURL = endpoint
	}
	return &ResendMailer{apiClient: client, client: client.Emails, fromEmail: fromEmail}, nil
}

func (m *ResendMailer) Name() string {
	return ProviderResend
}

func (m *ResendMailer) Send(ctx context.Context, message Message) error {
	_, err := m.client.SendWithContext(ctx, &resend.SendEmailRequest{
		From:    m.fromEmail,
		To:      []string{message.To},
		Subject: message.Subject,
		Text:    message.Text,
		Html:    message.HTML,
	})
	if err != nil {
		return fmt.Errorf("send email with Resend: %w", err)
	}
	return nil
}
