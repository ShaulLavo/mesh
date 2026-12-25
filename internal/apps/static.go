package apps

import (
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/shaul/mesh/internal/serve"
)

const (
	acceptEncoding  = "Accept-Encoding"
	contentEncoding = "Content-Encoding"
	identityCoding  = "identity"
	brotliCoding    = "br"
	gzipCoding      = "gzip"
)

type staticSite struct {
	root     string
	revision string
	headers  staticHeaders
}

// Keep load failures on this snapshot. Renewing an app must not persist a
// temporary serving problem as the revision's durable readiness.
func (snap *appSnapshot) summary() Record {
	rec := snap.record
	if snap.staticProblem != "" {
		rec.Ready = false
	}
	return rec
}

func (snap *appSnapshot) initStatic() {
	rec := snap.record
	if rec.Status != statusActive || !rec.Ready || rec.Kind != kindStatic || snap.ws.Root == "" {
		return
	}
	site := staticSite{root: snap.ws.Root, revision: rec.Revision}
	headers, err := loadStaticHeaders(site.root)
	if err == nil {
		site.headers = headers
		snap.staticHandler, err = serve.StaticSite(rec.ID, site.root, site.respond)
	}
	if err != nil {
		snap.staticProblem = err.Error()
		log.Printf("app %s: cannot serve static revision %s: %v", rec.ID, rec.Revision, err)
	}
}

func (s staticSite) respond(w http.ResponseWriter, r *http.Request, original serve.StaticFile) {
	if s.headers.hidden(original.Info) {
		http.NotFound(w, r)
		return
	}
	header := w.Header()
	header.Add("Vary", acceptEncoding)
	selected, coding := s.selectFile(r, original)
	if coding == "" {
		http.Error(w, "No acceptable encoding.", http.StatusNotAcceptable)
		return
	}
	if coding != identityCoding {
		defer func() { _ = selected.File.Close() }()
		header.Set(contentEncoding, coding)
		// A multipart envelope is not itself Brotli or gzip encoded. Send the
		// whole representation for a multi-range request (RFC 9110 §14.2).
		if strings.Contains(r.Header.Get("Range"), ",") {
			r.Header.Del("Range")
		}
	}
	header.Set("Content-Type", staticContentType(original))
	s.headers.apply(header, r.URL.Path)
	if header.Get(cacheControlHeader) != cacheNoStore {
		setPrivateCachePolicy(&http.Response{Header: header, StatusCode: http.StatusOK})
	}
	// Revisions are immutable. Include the path and coding so a validator for
	// one file cannot satisfy a request for another in the same upload.
	key := sha256.Sum256([]byte(s.revision + "\x00" + string(original.Path) + "\x00" + coding))
	info := selected.Info
	header.Set("ETag", fmt.Sprintf(`"%x-%x-%x"`, key, info.Size(), info.ModTime().UnixNano()))
	http.ServeContent(staticResponse{w, info.Size()}, r, original.Info.Name(), info.ModTime(), selected.File)
}

func (s staticSite) selectFile(r *http.Request, original serve.StaticFile) (serve.StaticFile, string) {
	accepted := strings.Join(r.Header.Values(acceptEncoding), ",")
	if accepted == "" {
		return original, identityCoding
	}
	for _, coding := range acceptedCodings(accepted) {
		if coding == identityCoding {
			return original, coding
		}
		suffix := serve.LiteralRootPath(".br")
		if coding == gzipCoding {
			suffix = ".gz"
		}
		name := original.Path + suffix
		file, info, err := name.Open(s.root)
		if err != nil {
			continue
		}
		if info.IsDir() || s.headers.hidden(info) {
			_ = file.Close()
			continue
		}
		return serve.StaticFile{File: file, Info: info, Path: name}, coding
	}
	return serve.StaticFile{}, ""
}

func staticContentType(original serve.StaticFile) string {
	if mediaType := mime.TypeByExtension(path.Ext(original.Info.Name())); mediaType != "" {
		return mediaType
	}
	// Sniff the original bytes even when sending a sidecar.
	var sample [512]byte
	n, _ := original.File.ReadAt(sample[:], 0)
	return http.DetectContentType(sample[:n])
}

type staticResponse struct {
	http.ResponseWriter
	size int64
}

func (w staticResponse) WriteHeader(status int) {
	// ServeContent skips length for encoded 200s and clears cache policy
	// on range errors. Never attach the sidecar length to a 304 or 412.
	if status == http.StatusOK && w.Header().Get(contentEncoding) != "" {
		w.Header().Set("Content-Length", strconv.FormatInt(w.size, 10))
	}
	if status >= http.StatusBadRequest {
		w.Header().Set(cacheControlHeader, cacheNoStore)
		w.Header().Del(contentEncoding)
		w.Header().Del("ETag")
	}
	w.ResponseWriter.WriteHeader(status)
}

// ReadFrom keeps net/http's optimized file transfer available to ServeContent.
func (w staticResponse) ReadFrom(src io.Reader) (int64, error) {
	n, err := io.Copy(w.ResponseWriter, src)
	if err != nil {
		return n, fmt.Errorf("app: send static file: %w", err)
	}
	return n, nil
}
