package notify

import (
	"log/slog"

	"github.com/tenderradar/backend/internal/config"
)

// TransportFromConfig builds the Sender and TokenSigner the api and worker both
// need, so there is exactly one place where "is mail on?" is decided.
//
// Without SMTP_ADDR the api still needs a signer (to mint links) but sends
// nothing; the worker gets the NoopSender, which logs every digest as unsent
// rather than pretending. That asymmetry is deliberate: a developer browsing the
// site should see working unsubscribe links even with no mail server.
func TransportFromConfig(cfg *config.Config, log *slog.Logger) (Sender, *TokenSigner) {
	secret := cfg.UnsubscribeSecret
	if secret == "" {
		secret = cfg.JWTSecret
		log.Warn("UNSUBSCRIBE_SECRET is not set — falling back to JWT_SECRET; " +
			"rotating the JWT secret will invalidate every unsubscribe link in the wild")
	}
	signer := NewTokenSigner(secret, 0)

	if cfg.SMTPAddr == "" {
		log.Warn("SMTP_ADDR is not set — digests will be queued but never delivered")
		return NoopSender{}, signer
	}

	sender, err := NewSMTPSender(SMTPConfig{
		Addr:        cfg.SMTPAddr,
		From:        cfg.SMTPFrom,
		FromName:    cfg.SMTPFromName,
		Username:    cfg.SMTPUsername,
		Password:    cfg.SMTPPassword,
		ImplicitTLS: cfg.SMTPImplicitTLS,
		RequireTLS:  cfg.SMTPRequireTLS,
		Timeout:     cfg.SMTPTimeout,
	})
	if err != nil {
		log.Error("mail transport misconfigured — digests will not be sent", "err", err)
		return NoopSender{}, signer
	}
	log.Info("mail transport ready", "transport", sender.Describe())
	return sender, signer
}
