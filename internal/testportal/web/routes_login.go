package web

import (
	"log/slog"
	"net/http"

	"github.com/sapieonic/gossip/internal/testportal/auth"
)

// LoginBodyLimit is the body limit of POST /login (§4.12).
const LoginBodyLimit = 4 << 10

// LoginData is the data of the login page.
type LoginData struct {
	Token   string // the pre-session form token
	Message string // shown in an error box; "" for none
	Locked  bool   // adds "try again later"
}

// wrongLogin is shown for a wrong user name or password, and for a locked client (which
// also gets "try again later"): the two must not be told apart otherwise.
const wrongLogin = "Wrong user name or password."

// routesLogin registers GET and POST /login and POST /logout (§4.2).
func (s *Server) routesLogin() {
	s.public("GET /login", s.loginPage)
	s.public("POST /login", s.loginPost, BodyLimit(LoginBodyLimit))
	s.action("POST /logout", s.logout)
}

// loginTokens returns the login form protection of Deps.Auth, or nil when it has none (the
// login then always fails closed).
func (s *Server) loginTokens() auth.LoginTokens {
	lt, _ := s.d.Auth.(auth.LoginTokens)
	return lt
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.d.Auth.Session(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, LoginData{})
}

// renderLogin renders the login page with a fresh pre-session token.
func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, d LoginData) {
	lt := s.loginTokens()
	if lt == nil {
		s.renderError(w, r, http.StatusInternalServerError, "Sign-in is not available.")
		return
	}
	tok, err := lt.LoginToken(w, r)
	if err != nil {
		s.d.Log.Error("login token failed", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Sign-in is not available right now.")
		return
	}
	d.Token = tok
	s.renderStatus(w, r, status, "login", "index", d)
}

// loginPost checks the pre-session token (the route has no session, so no RequireCSRF),
// then the credentials. A good login redirects to the Status page.
func (s *Server) loginPost(w http.ResponseWriter, r *http.Request) {
	lt := s.loginTokens()
	if lt == nil || !lt.CheckLoginToken(r) {
		s.d.Audit.Audit(r, "csrf.reject", slog.String("route", "POST /login"), slog.Int("result", http.StatusForbidden))
		s.renderLogin(w, r, http.StatusForbidden, LoginData{Message: "The sign-in form expired or came from another site. Please try again."})
		return
	}
	user := r.PostFormValue("username")
	ok, locked := s.d.Auth.Login(w, r, user, r.PostFormValue("password"))
	switch {
	case locked:
		s.d.Audit.Audit(r, "login.locked", slog.Int("result", http.StatusTooManyRequests))
		s.renderLogin(w, r, http.StatusTooManyRequests, LoginData{Message: wrongLogin, Locked: true})
	case !ok:
		s.d.Audit.Audit(r, "login.fail", slog.Int("result", http.StatusUnauthorized))
		s.renderLogin(w, r, http.StatusUnauthorized, LoginData{Message: wrongLogin})
	default:
		s.d.Audit.Audit(r, "login.ok", slog.String("user", user), slog.Int("result", http.StatusSeeOther))
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.d.Audit.Audit(r, "logout", slog.Int("result", http.StatusSeeOther))
	s.d.Auth.Logout(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
