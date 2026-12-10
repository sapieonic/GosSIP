package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// Templates (templates/ in the embedded FS):
//
//	layout.html                    defines "layout": banner, nav, CSRF; calls "title" and "content"
//	<area>/<name>.html             a page: defines "content" (and optionally "title")
//	<area>/<name>.partial.html     partials: each defines one or more named templates, available
//	                               to every page of the area and renderable on their own
//
// Each page is parsed into its own set (layout + the area's partials + the page), so pages of
// one area may all define "content". Pages and partials are executed with a View: the page
// data is .Data, the layout data .Layout.

// Banner is shown on every page (ADR 0031).
const Banner = "Test portal: not for production"

// Layout is the data every page and partial gets as .Layout.
type Layout struct {
	Banner        string // Banner, plus " (dev mode)" when a dev switch is on
	DevMode       bool
	User          string // "" when not logged in
	CSRF          string // the session's CSRF token, "" when not logged in
	HXHeaders     string // {"X-CSRF-Token":"…"} for <body hx-headers>, "" when not logged in
	EdgeBootID    string // from Repush.Status
	EdgeVersion   string
	PortalVersion string
	ConsumerID    string
	Area          string // the area being rendered, for the nav
	Path          string // r.URL.Path
	Now           time.Time
}

// View is what templates are executed with.
type View struct {
	Layout Layout
	Data   any
}

// ErrorData is the data of the common/error page and the common "errorbox" partial.
type ErrorData struct {
	Status     int
	StatusText string
	Message    string
}

// funcs are the template functions. WP1 may add to them (static URL hashing replaces
// staticURL).
func (s *Server) funcs() template.FuncMap {
	return template.FuncMap{
		"static":     s.staticURL,
		"pathEscape": url.PathEscape,
		"utc":        func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") },
	}
}

// staticURL returns the URL of a file under static/. WP1 replaces it with the hashed name.
func (s *Server) staticURL(name string) string { return "/static/" + strings.TrimPrefix(name, "/") }

func (s *Server) loadTemplates() error {
	s.pages = map[string]*template.Template{}
	s.partials = map[string]*template.Template{}
	areas, err := fs.ReadDir(files, "templates")
	if err != nil {
		return fmt.Errorf("web: templates: %w", err)
	}
	for _, a := range areas {
		if !a.IsDir() {
			continue
		}
		area := a.Name()
		dir := "templates/" + area
		partials, err := fs.Glob(files, dir+"/*.partial.html")
		if err != nil {
			return err
		}
		all, err := fs.Glob(files, dir+"/*.html")
		if err != nil {
			return err
		}
		pt := template.New(area).Funcs(s.funcs())
		if len(partials) > 0 {
			if pt, err = pt.ParseFS(files, partials...); err != nil {
				return fmt.Errorf("web: templates of %s: %w", area, err)
			}
		}
		s.partials[area] = pt
		for _, f := range all {
			if strings.HasSuffix(f, ".partial.html") {
				continue
			}
			name := strings.TrimSuffix(path.Base(f), ".html")
			t := template.New(name).Funcs(s.funcs())
			pats := append([]string{"templates/layout.html"}, partials...)
			if t, err = t.ParseFS(files, append(pats, f)...); err != nil {
				return fmt.Errorf("web: template %s: %w", f, err)
			}
			if t.Lookup("content") == nil {
				return fmt.Errorf("web: template %s does not define \"content\"", f)
			}
			s.pages[area+"/"+name] = t
		}
	}
	return nil
}

// layout builds the layout data of a request.
func (s *Server) layout(r *http.Request, area string) Layout {
	cfg := s.d.Cfg
	l := Layout{
		Banner:        Banner,
		DevMode:       cfg.DevMode(),
		PortalVersion: s.d.Version,
		ConsumerID:    cfg.ConsumerID,
		Area:          area,
		Path:          r.URL.Path,
		Now:           s.d.Clock(),
	}
	if l.DevMode {
		l.Banner += " (dev mode)"
	}
	if sess, ok := s.d.Auth.Session(r); ok {
		l.User, l.CSRF = sess.User, sess.CSRF
		h, _ := json.Marshal(map[string]string{"X-CSRF-Token": sess.CSRF})
		l.HXHeaders = string(h)
	}
	st := s.d.Repush.Status()
	l.EdgeBootID, l.EdgeVersion = st.BootID, st.Version
	return l
}

// render writes the page area/name with status 200.
func (s *Server) render(w http.ResponseWriter, r *http.Request, area, name string, data any) {
	s.renderStatus(w, r, http.StatusOK, area, name, data)
}

// renderStatus writes the page area/name inside the layout with the given status. The page
// is executed into a buffer first, so a template error gives a clean 500.
func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, area, name string, data any) {
	t, ok := s.pages[area+"/"+name]
	if !ok {
		s.templateFailed(w, r, fmt.Errorf("no page %s/%s", area, name))
		return
	}
	s.execute(w, r, status, t, "layout", View{Layout: s.layout(r, area), Data: data})
}

// renderPartial writes the partial template name of area on its own (an htmx fragment),
// with status 200.
func (s *Server) renderPartial(w http.ResponseWriter, r *http.Request, area, name string, data any) {
	s.renderPartialStatus(w, r, http.StatusOK, area, name, data)
}

// renderPartialStatus is renderPartial with a status. Note that htmx 2 does not swap 4xx
// and 5xx answers by default.
func (s *Server) renderPartialStatus(w http.ResponseWriter, r *http.Request, status int, area, name string, data any) {
	pt, ok := s.partials[area]
	if !ok || pt.Lookup(name) == nil {
		s.templateFailed(w, r, fmt.Errorf("no partial %q in %s", name, area))
		return
	}
	s.execute(w, r, status, pt, name, View{Layout: s.layout(r, area), Data: data})
}

// renderError writes an error page (or, for an htmx request, the "errorbox" fragment) with
// status and a message for the tester. The message is escaped like any template data.
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	d := ErrorData{Status: status, StatusText: http.StatusText(status), Message: msg}
	if r.Header.Get("HX-Request") == "true" {
		s.renderPartialStatus(w, r, status, "common", "errorbox", d)
		return
	}
	s.renderStatus(w, r, status, "common", "error", d)
}

func (s *Server) execute(w http.ResponseWriter, r *http.Request, status int, t *template.Template, name string, v View) {
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, v); err != nil {
		s.templateFailed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) templateFailed(w http.ResponseWriter, r *http.Request, err error) {
	s.d.Log.Error("template failed", "path", r.URL.Path, "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}
