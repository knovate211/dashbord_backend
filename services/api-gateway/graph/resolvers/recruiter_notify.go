package resolvers

import (
	"strings"

	"go.uber.org/zap"
)

// notifyRecruiter tells someone they can now run a company's hiring tests, and
// how to sign in. It is separate from notifyNewUser because that message points
// at the student portal, where a recruiter has nothing to do.
//
// password is "" for an account that already had one; the message then says to
// use it. Returns whether a message was queued. Sending happens in the
// background for the same reason as notifyNewUser: the account is already saved.
func (m *userMailer) notifyRecruiter(name, email, company, password string) bool {
	if m == nil || !m.enabled() {
		return false
	}
	msg := m.recruiterMessage(name, email, company, password)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				m.log.Error("recruiter email panicked", zap.Any("panic", r))
			}
		}()
		if err := m.sendMail([]string{email}, msg); err != nil {
			m.log.Error("recruiter email failed to send", zap.String("email", email), zap.Error(err))
			return
		}
		m.log.Info("recruiter email sent", zap.String("email", email))
	}()
	return true
}

// recruiterMessage builds the whole message, headers included.
func (m *userMailer) recruiterMessage(name, email, company, password string) []byte {
	greeting := "Hi,"
	if n := strings.TrimSpace(name); n != "" {
		greeting = "Hi " + n + ","
	}

	lines := []string{
		greeting,
		"",
		"You now have access to the Knovete hiring panel for " + company + ".",
		"There you can create tests, invite candidates and see their results.",
		"",
	}
	if m.staffURL != "" {
		lines = append(lines, "  Login page:  "+m.staffURL)
	}
	lines = append(lines, "  Email:       "+email)
	if password != "" {
		lines = append(lines,
			"  Password:    "+password,
			"",
			"For your security, please change this password after you sign in the",
			"first time. You can set a new one from the \"Forgot password?\" link on",
			"the login page at any time.")
	} else {
		lines = append(lines, "", "Sign in with the Knovete password you already have.")
	}
	lines = append(lines,
		"",
		"If you were not expecting this email, you can ignore it.",
		"",
		"— The Knovete team")

	return []byte(strings.Join([]string{
		"From: " + m.from,
		"To: " + email,
		"Subject: Your Knovete hiring panel access",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		strings.Join(lines, "\n"),
	}, "\r\n"))
}
