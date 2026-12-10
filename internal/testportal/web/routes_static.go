package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// Static files (§4.12). Every file under static/ is served under a content-hashed name,
// "css/portal.css" → "/static/css/portal.<hash>.css", with an immutable Cache-Control; the
// template function static returns that name. The plain name is also served, with
// Cache-Control: no-cache, for references the templates cannot rewrite (a worklet loaded
// by a script, say).

// staticHashLen is the number of hex digits of SHA-256 in a hashed name.
const staticHashLen = 12

// staticFile is one embedded static file.
type staticFile struct {
	body  []byte
	ctype string
	plain bool // served under its plain name (no-cache) rather than its hashed name
}

// hashedName inserts the content hash before the extension: dir/name.<hash>.ext.
func hashedName(name string, body []byte) string {
	sum := sha256.Sum256(body)
	h := hex.EncodeToString(sum[:])[:staticHashLen]
	ext := path.Ext(name)
	return strings.TrimSuffix(name, ext) + "." + h + ext
}

// The embedded files never change, so they are indexed once for every Server.
var (
	staticOnce  sync.Once
	staticErr   error
	staticFiles map[string]staticFile // served path (after /static/) → file
	staticNames map[string]string     // plain name → hashed URL
)

// loadStatic indexes every file under static/.
func loadStatic() error {
	staticOnce.Do(func() { staticErr = indexStatic() })
	return staticErr
}

func indexStatic() error {
	staticFiles = map[string]staticFile{}
	staticNames = map[string]string{}
	return fs.WalkDir(files, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(p, "static/")
		ctype := mime.TypeByExtension(path.Ext(name))
		if ctype == "" {
			ctype = http.DetectContentType(body)
		}
		hashed := hashedName(name, body)
		staticFiles[hashed] = staticFile{body: body, ctype: ctype}
		staticFiles[name] = staticFile{body: body, ctype: ctype, plain: true}
		staticNames[name] = "/static/" + hashed
		return nil
	})
}

// staticURL returns the URL of a file under static/: its hashed name, or the plain path
// for a name that does not exist (which then answers 404, caught by the tests).
func (s *Server) staticURL(name string) string {
	_ = loadStatic()
	name = strings.TrimPrefix(name, "/")
	if u, ok := staticNames[name]; ok {
		return u
	}
	return "/static/" + name
}

// routesStatic serves the embedded static files under /static/.
func (s *Server) routesStatic() {
	if err := loadStatic(); err != nil {
		panic(err)
	}
	s.public("GET /static/{file...}", func(w http.ResponseWriter, r *http.Request) {
		f, ok := staticFiles[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", f.ctype)
		if f.plain {
			h.Set("Cache-Control", "no-cache")
		} else {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.body))
	})
}
