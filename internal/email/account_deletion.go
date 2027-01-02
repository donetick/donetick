package email

import (
	"context"
	"strings"

	"donetick.com/core/logging"
	gomail "gopkg.in/gomail.v2"
)

const accountDeletionSubject = "Confirm your Donetick account deletion"

// The body is sent inline by every provider, so SMTP2Go needs no dashboard
// template for it.
const accountDeletionHTML = `<!DOCTYPE html>
<html lang="en">
<body style="margin:0;padding:32px 16px;background-color:#FFFFFF;font-family:Segoe UI,Helvetica Neue,Arial,sans-serif;color:#333333;">
<div style="max-width:480px;margin:0 auto;">
<h1 style="font-size:24px;">Delete your Donetick account?</h1>
<p style="font-size:14px;line-height:21px;">We received a request to permanently delete your account and its data. You will be asked to confirm before anything is deleted.</p>
<p style="margin:24px 0;"><a href="{{deletionURL}}" style="display:inline-block;padding:12px 24px;border-radius:10px;background-color:#c41c1c;color:#FFFFFF;font-size:16px;font-weight:600;text-decoration:none;">Review account deletion</a></p>
<p style="font-size:14px;line-height:21px;">This link expires in 30 minutes and works once.</p>
<p style="font-size:14px;line-height:21px;">If you did not request this, do not open the link. Your account will stay as it is, but someone may have access to your signed-in session, so sign out of all devices.</p>
</div>
</body>
</html>`

const accountDeletionText = `Delete your Donetick account?

We received a request to permanently delete your account and its data. You will be asked to confirm before anything is deleted:

{{deletionURL}}

This link expires in 30 minutes and works once.

If you did not request this, do not open the link. Your account will stay as it is, but someone may have access to your signed-in session, so sign out of all devices.
`

// accountDeletionURL puts the token in the fragment, which browsers never send
// to a server, keeping it out of access logs and Referer headers.
func accountDeletionURL(appHost, token string) string {
	return appHost + "/account/delete#token=" + token
}

func accountDeletionBodies(url string) (htmlBody, textBody string) {
	return strings.Replace(accountDeletionHTML, "{{deletionURL}}", url, 1),
		strings.Replace(accountDeletionText, "{{deletionURL}}", url, 1)
}

func (es *EmailSender) SendAccountDeletionEmail(c context.Context, to, token string) error {
	url := accountDeletionURL(es.appHost, token)
	htmlBody, textBody := accountDeletionBodies(url)

	msg := gomail.NewMessage()
	msg.SetHeader("From", es.fromMail)
	msg.SetHeader("To", to)
	msg.SetHeader("Subject", accountDeletionSubject)
	msg.SetBody("text/plain", textBody)
	msg.AddAlternative("text/html", htmlBody)

	if err := es.client.DialAndSend(msg); err != nil {
		// Same opt-in as password reset, for instances without working email.
		if es.logRawURL {
			logging.FromContext(c).Infof("\n\n\n=== ACCOUNT DELETION LINK ===\nUser: %s\nURL:  %s\n==================================================\n\n\n", to, url)
			return nil
		}
		return err
	}
	return nil
}

func (s *SMTP2GoSender) SendAccountDeletionEmail(c context.Context, to, token string) error {
	htmlBody, textBody := accountDeletionBodies(accountDeletionURL(s.appHost, token))
	return s.send(smtp2goEmailRequest{
		Sender:   s.fromMail,
		To:       []string{to},
		Subject:  accountDeletionSubject,
		HTMLBody: htmlBody,
		TextBody: textBody,
	})
}
