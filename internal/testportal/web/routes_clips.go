package web

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/sapieonic/gossip/internal/testportal/media"
)

// clipsData is the data of the clips page.
type clipsData struct {
	Clips    []media.ClipInfo
	MaxClips int
	MaxMiB   int
	Added    *media.ClipInfo
	Error    string
}

// clipUploadLimit is the body limit of an upload: the file plus room for the form fields.
const clipUploadLimit = media.MaxUploadBytes + 64<<10

// routesClips registers the Clips pages (§4.7). Owned by WP3.
func (s *Server) routesClips() {
	s.page("GET /clips", s.clipsPage)
	s.action("POST /clips", s.clipUpload, BodyLimit(clipUploadLimit), SlowBody())
	s.action("POST /clips/{id}/delete", s.clipDelete)
}

func (s *Server) clipsData() clipsData {
	return clipsData{Clips: s.d.Clips.List(), MaxClips: media.MaxClips, MaxMiB: media.MaxUploadBytes >> 20}
}

func (s *Server) clipsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "clips", "index", s.clipsData())
}

func (s *Server) clipUpload(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg, result string) {
		s.d.Audit.Audit(r, "clip.upload", slog.String("result", result))
		d := s.clipsData()
		d.Error = msg
		s.renderStatus(w, r, status, "clips", "index", d)
	}
	// The route wraps the body in http.MaxBytesReader(clipUploadLimit) before any middleware.
	if err := r.ParseMultipartForm(clipUploadLimit); err != nil { //nolint:gosec // G120: bounded by the route's body limit

		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			fail(http.StatusRequestEntityTooLarge, "The file is larger than "+strconv.Itoa(media.MaxUploadBytes>>20)+" MiB.", "413")
			return
		}
		fail(http.StatusBadRequest, "The upload could not be read.", "400")
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	f, hdr, err := r.FormFile("file")
	if err != nil {
		fail(http.StatusBadRequest, "Choose a WAV file to upload.", "400")
		return
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, media.MaxUploadBytes+1))
	if err != nil {
		fail(http.StatusBadRequest, "The upload could not be read.", "400")
		return
	}
	if len(raw) > media.MaxUploadBytes {
		fail(http.StatusRequestEntityTooLarge, "The file is larger than "+strconv.Itoa(media.MaxUploadBytes>>20)+" MiB.", "413")
		return
	}
	id := r.FormValue("id")
	if id == "" {
		id = media.ClipIDFromName(hdr.Filename)
	}
	if !media.ClipIDPattern.MatchString(id) {
		fail(http.StatusBadRequest, "Give a clip id: 1 to 64 characters, lower-case letters, digits, '-' and '_', starting with a letter or digit.", "400")
		return
	}
	info, err := s.d.Clips.Add(id, raw)
	if errors.Is(err, media.ErrDecodeBusy) {
		w.Header().Set("Retry-After", "5")
		fail(http.StatusServiceUnavailable, "Another clip is being decoded. Try again in a few seconds.", "503")
		return
	}
	if err != nil {
		fail(http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), "media: "), "422")
		return
	}
	s.d.Audit.Audit(r, "clip.upload", slog.String("clip_id", id), slog.String("result", "201"))
	d := s.clipsData()
	d.Added = &info
	s.renderStatus(w, r, http.StatusCreated, "clips", "index", d)
}

func (s *Server) clipDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !media.ClipIDPattern.MatchString(id) {
		s.renderError(w, r, http.StatusNotFound, "No such clip.")
		return
	}
	s.d.Clips.Delete(id)
	s.d.Audit.Audit(r, "clip.delete", slog.String("clip_id", id), slog.String("result", "303"))
	http.Redirect(w, r, "/clips", http.StatusSeeOther)
}
