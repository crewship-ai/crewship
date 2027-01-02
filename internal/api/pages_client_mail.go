package api

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// clientMailApp is what the e-mail says about the App, in the language lang of it.
type clientMailApp struct{ name, workspace, lang string }

// SetClientMail wires how links are mailed. base is the public origin of the
// server: an address in an e-mail never comes from a request. background runs
// the work of a request that has been answered.
func (h *PageHandler) SetClientMail(m mailer.Mailer, base *url.URL, background func(context.Context, func(context.Context))) {
	h.clientMail, h.clientBase, h.clientBackground = m, base, background
}

func (h *PageHandler) clientMailReady() bool {
	return h.clientMail != nil && h.clientMail.Configured() && h.clientBase != nil
}

// clientLinkURL is the address of a link. The token is behind #, so a browser
// sends it to no server and in no Referer. Without a public address of the
// server it is a path, for the caller to complete.
func (h *PageHandler) clientLinkURL(id, token string) string {
	link := "/c/" + url.PathEscape(id) + "#" + token
	if h.clientBase != nil {
		return h.clientBase.String() + link
	}
	return link
}

// mailClientLink reports sent, failed or not_configured. Nothing of the
// message is logged: it holds the link.
func (h *PageHandler) mailClientLink(ctx context.Context, app clientMailApp, id, to, link string, code bool, expires time.Time) string {
	if !h.clientMailReady() {
		return "not_configured"
	}
	ctx, cancel := context.WithTimeout(ctx, accountMailSendTimeout)
	defer cancel()
	if err := h.clientMail.Send(ctx, clientLinkMessage(app, to, link, code, expires)); err != nil {
		if h.logger != nil {
			// A mail service can repeat the address or the text in its error.
			h.logger.Error("client link was not mailed", "recipient_id", id, "error_type", fmt.Sprintf("%T", err))
		}
		return "failed"
	}
	return "sent"
}

// clientMailWords are the sentences of the e-mail in one language of an App.
type clientMailWords struct {
	title, noAccount, openHere, open, about, code, copy string
	date                                                func(time.Time) string
}

var clientMailLanguages = map[string]clientMailWords{
	"en": {
		title: "%s shared “%s” with you", noAccount: "You don't need an account.", openHere: "Open it here:", open: "Open",
		about: "This link is only for you and works until %s. Anyone who has it can open the page and answer in your name, so please don't forward it.",
		code:  "You will also need the access code that the sender gave you.",
		copy:  "Or copy this address into your browser:",
		date:  func(t time.Time) string { return t.Format("2 January 2006") },
	},
	"cs": {
		title: "%s s vámi sdílí „%s“", noAccount: "Nepotřebujete žádný účet.", openHere: "Otevřete tady:", open: "Otevřít",
		about: "Odkaz je jen pro vás a platí do %s. Kdo ho má, může stránku otevřít a odpovídat vaším jménem, proto ho prosím nepřeposílejte.",
		code:  "Budete potřebovat i přístupový kód, který vám dal odesílatel.",
		copy:  "Nebo zkopírujte tuto adresu do prohlížeče:",
		date: func(t time.Time) string {
			months := [...]string{"ledna", "února", "března", "dubna", "května", "června", "července", "srpna", "září", "října", "listopadu", "prosince"}
			return fmt.Sprintf("%d. %s %d", t.Day(), months[t.Month()-1], t.Year())
		},
	},
}

func clientLinkMessage(app clientMailApp, to, link string, code bool, expires time.Time) mailer.Message {
	line := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	lang := app.lang
	words, ok := clientMailLanguages[lang]
	if !ok {
		lang = "en"
		words = clientMailLanguages[lang]
	}
	about := fmt.Sprintf(words.about, words.date(expires.UTC()))
	if code {
		about += " " + words.code
	}
	title := fmt.Sprintf(words.title, line(app.workspace), line(app.name))
	text := title + "\n\n" + words.noAccount + " " + words.openHere + "\n" + link + "\n\n" + about + "\n"
	body := fmt.Sprintf(`<!doctype html>
<html lang="%s"><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;max-width:560px;margin:0 auto;padding:32px;color:#18181b;">
<h2 style="margin:0 0 16px 0;font-size:20px;">%s</h2>
<p>%s</p>
<p style="margin:24px 0;"><a href="%s" style="display:inline-block;background:#2563eb;color:#fff;padding:12px 20px;border-radius:6px;text-decoration:none;font-weight:600;">%s</a></p>
<p style="color:#71717a;font-size:13px;">%s</p>
<p style="color:#71717a;font-size:13px;">%s<br><code style="word-break:break-all;">%s</code></p>
</body></html>`, lang, html.EscapeString(title), html.EscapeString(words.noAccount), html.EscapeString(link), html.EscapeString(words.open), html.EscapeString(about), html.EscapeString(words.copy), html.EscapeString(link))
	return mailer.Message{To: to, Subject: title, HTML: body, Text: text}
}

// AskClientLink mails a client a new link. The answer is the same for every
// address, and what depends on the address happens after it.
func (h *PageHandler) AskClientLink(w http.ResponseWriter, r *http.Request) {
	if !clientOwnRequest(w, r) || !h.admitClient(w, h.clients.ask, clientNetwork(r)) {
		return
	}
	var p struct {
		// ID is the recipient in the address of the old link, when there is one.
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	if !readClientBody(w, r, 4<<10, &p, "id", "email") {
		return
	}
	email, ok := clientEmail(p.Email)
	if !ok || len(p.ID) > 64 {
		replyCode(w, http.StatusBadRequest, "client_email_invalid", "Enter your e-mail address.")
		return
	}
	if !h.clientMailReady() {
		replyCode(w, http.StatusServiceUnavailable, "email_not_configured", "This server cannot send e-mail. Ask the person who sent you the link for a new one.")
		return
	}
	work := func(ctx context.Context) { h.mailAskedClientLinks(r.WithContext(ctx), p.ID, email) }
	if h.clientBackground != nil {
		h.clientBackground(r.Context(), work)
	} else {
		work(r.Context())
	}
	writeJSON(w, http.StatusAccepted, clientLinkAskedResponse{Accepted: true})
}

func (h *PageHandler) mailAskedClientLinks(r *http.Request, id, email string) {
	failed := func(err error) {
		if err != nil && h.logger != nil {
			h.logger.Error("client link asked for by e-mail was not made", "error", err)
		}
	}
	rows, err := h.db.QueryContext(r.Context(), `SELECT id FROM artifact_client_recipients WHERE email=?1 AND (?2='' OR id=?2) AND revoked_at IS NULL ORDER BY link_issued_at DESC LIMIT 10`, email, id)
	if err != nil {
		failed(err)
		return
	}
	var ids []string
	for rows.Next() {
		var one string
		if err = rows.Scan(&one); err == nil {
			ids = append(ids, one)
		}
	}
	if err = rows.Err(); err != nil {
		failed(err)
	}
	_ = rows.Close()
	for _, one := range ids {
		// Counted for the client who was found, so a request with a made-up ID
		// does not use up the tries of that address.
		if ok, _ := h.clients.askMail.Allow(h.clock.Now(), one); !ok {
			continue
		}
		token, hash, err := mintPagePublicToken()
		if err != nil {
			failed(err)
			return
		}
		var app clientMailApp
		var code bool
		var expires time.Time
		var notify func()
		err = h.clientWrite(r, one, func(ctx context.Context, tx *sql.Tx) (clientAccess, error) { return h.clientStanding(ctx, tx, one) },
			func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
				var days int
				if err := tx.QueryRowContext(ctx, `SELECT ttl_days FROM artifact_client_recipients WHERE id=?`, one).Scan(&days); err != nil {
					return err
				}
				expires = h.clock.Now().Add(time.Duration(days) * 24 * time.Hour)
				if err := execOneRow(ctx, tx, `UPDATE artifact_client_recipients SET next_token_hash=?,next_expires_at=? WHERE id=?`, hash, tsformat.Format(expires), one); err != nil {
					return err
				}
				source, err := releasedApp(ctx, tx, a.k)
				if err != nil {
					return err
				}
				app, code = clientMailApp{appkit.Title(source), a.workspace, appkit.Language(source)}, a.codeHash != ""
				notify, err = h.auditClientAccess(ctx, tx, a.k, a.actor(), auditActionClientLinkAsked, map[string]any{"recipient_id": one, "expires_at": tsformat.Format(expires)})
				return err
			})
		if err != nil {
			// A link that is no longer available is no failure of the server.
			if err != errClientLink {
				failed(err)
			}
			continue
		}
		notify()
		h.mailClientLink(r.Context(), app, one, email, h.clientLinkURL(one, token), code, expires)
	}
}
