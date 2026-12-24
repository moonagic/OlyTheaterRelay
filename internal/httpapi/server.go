// Package httpapi exposes the OlyTheaterRelay HTTP API and the embedded portal.
package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"olytheaterrelay/internal/auth"
	"olytheaterrelay/internal/canonical"
	"olytheaterrelay/internal/imagecache"
	"olytheaterrelay/internal/ratelimit"
	"olytheaterrelay/internal/relay"
	"olytheaterrelay/internal/upstream"
	"olytheaterrelay/web"
)

// Error codes returned by the HTTP layer.
const (
	CodePathNotAllowed      = "ERR_PATH_NOT_ALLOWED"
	CodeMethodNotAllowed    = "ERR_METHOD_NOT_ALLOWED"
	CodeURLTooLong          = "ERR_URL_TOO_LONG"
	CodeRateLimited         = "ERR_RATE_LIMITED"
	CodeBadRequest          = "ERR_BAD_REQUEST"
	CodeNotFound            = "ERR_NOT_FOUND"
	CodeUpstreamUnavailable = "ERR_UPSTREAM_UNAVAILABLE"
)

var (
	imageSizes = map[string]bool{
		"w185": true, "w342": true, "w500": true, "w780": true, "w1280": true,
	}
	imageFileRe = regexp.MustCompile(`^[A-Za-z0-9_-]{10,64}\.(jpg|png|webp)$`)
	clientIDRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// Config configures the HTTP server.
type Config struct {
	MaxURLLength int
	TrustProxy   bool
	Now          func() time.Time
	Auth         *auth.Authenticator
	APILimiter   *ratelimit.Limiter
	IMGLimiter   *ratelimit.Limiter
	Relay        *relay.Service
	ImageCache   *imagecache.Cache
	Upstream     *upstream.Client
	Logger       *slog.Logger
	WebFS        fs.FS
}

// Server is the HTTP handler for the relay.
type Server struct {
	cfg Config
	now func() time.Time
	log *slog.Logger
	web fs.FS
}

// New creates a Server.
func New(cfg Config) *Server {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	webFS := cfg.WebFS
	if webFS == nil {
		webFS = web.FS()
	}
	if cfg.MaxURLLength <= 0 {
		cfg.MaxURLLength = 2048
	}
	return &Server{cfg: cfg, now: now, log: logger, web: webFS}
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(b)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	nowUnix := s.now().Unix()
	reqID := requestID(r)

	sw.Header().Set("X-Oly-Server-Time", strconv.FormatInt(nowUnix, 10))
	sw.Header().Set("X-Oly-Request-Id", reqID)

	s.route(sw, r)

	status := sw.status
	if status == 0 {
		status = 200
	}
	s.log.Info("request",
		"method", r.Method,
		"path", r.URL.Path,
		"status", status,
		"cache", sw.Header().Get("X-Oly-Cache"),
		"duration_ms", time.Since(start).Milliseconds(),
		"request_id", reqID,
	)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	switch {
	case path == "/health":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w)
			return
		}
		w.Header().Set("X-Oly-Cache", relay.CacheBypass)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"ts":     s.now().Unix(),
		})
		return

	case path == "/":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w)
			return
		}
		s.serveIndex(w)
		return

	case strings.HasPrefix(path, "/assets/"):
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w)
			return
		}
		s.serveAsset(w, strings.TrimPrefix(path, "/assets/"))
		return
	}

	// API paths: method, length, whitelist, rate limit, auth.
	if r.Method != http.MethodGet {
		s.methodNotAllowed(w)
		return
	}
	if len(r.RequestURI) > s.cfg.MaxURLLength {
		s.writeError(w, http.StatusRequestURITooLong, CodeURLTooLong, "Request URL is too long", 0)
		return
	}

	isImage := strings.HasPrefix(path, "/v1/img/")
	isTMDB := strings.HasPrefix(path, "/v1/tmdb/")
	if !isImage && !isTMDB {
		s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
		return
	}

	var (
		route   canonical.Route
		imgSize string
		imgFile string
	)
	if isImage {
		size, file, ok := parseImagePath(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Image path or size is not allowed", 0)
			return
		}
		imgSize, imgFile = size, file
	} else {
		var ok bool
		route, ok = canonical.ResolveTMDB(path)
		if !ok {
			s.writeError(w, http.StatusForbidden, CodePathNotAllowed, "Path is not in the whitelist", 0)
			return
		}
	}

	if retry := s.checkRateLimit(r, isImage); retry > 0 {
		s.writeError(w, http.StatusTooManyRequests, CodeRateLimited, "Rate limit exceeded", retry)
		return
	}

	if _, aerr := s.cfg.Auth.Verify(r, !isImage); aerr != nil {
		w.Header().Set("X-Oly-Server-Time", strconv.FormatInt(aerr.ServerTime, 10))
		s.writeError(w, http.StatusUnauthorized, aerr.Code, aerr.Message, 0)
		return
	}

	if isImage {
		s.serveImage(w, r, imgSize, imgFile)
		return
	}
	s.serveTMDB(w, r, route)
}

func (s *Server) serveTMDB(w http.ResponseWriter, r *http.Request, route canonical.Route) {
	creq, err := canonical.Canonicalize(route, r.URL.Path, r.URL.RawQuery)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, CodeBadRequest, "Invalid query encoding", 0)
		return
	}
	res, serr := s.cfg.Relay.GetJSON(creq)
	if serr != nil {
		s.writeError(w, serr.Status, serr.Code, serr.Message, serr.RetryAfter)
		return
	}
	w.Header().Set("X-Oly-Cache", res.CacheStatus)
	if res.Entry.Status == http.StatusNotFound {
		s.writeError(w, http.StatusNotFound, CodeNotFound, "Resource not found on upstream", 0)
		return
	}
	ct := res.Entry.ContentType
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	if res.Entry.ETag != "" {
		w.Header().Set("ETag", res.Entry.ETag)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Entry.Body)
}

func (s *Server) serveImage(w http.ResponseWriter, r *http.Request, size, file string) {
	if p, ok := s.cfg.ImageCache.Get(size, file); ok {
		w.Header().Set("X-Oly-Cache", relay.CacheHitDisk)
		s.serveImageFile(w, r, p, file)
		return
	}

	resp, err := s.cfg.Upstream.FetchImage(r.Context(), size, file)
	if err != nil {
		if upstream.IsTimeout(err) {
			s.writeError(w, http.StatusGatewayTimeout, CodeUpstreamUnavailable, "Upstream image CDN timed out", 0)
		} else {
			s.writeError(w, http.StatusBadGateway, CodeUpstreamUnavailable, "Upstream image CDN unavailable", 0)
		}
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		s.writeError(w, http.StatusNotFound, CodeNotFound, "Image not found on upstream", 0)
		return
	case http.StatusTooManyRequests:
		retry := 0
		if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 {
			retry = n
		}
		s.writeError(w, http.StatusTooManyRequests, CodeRateLimited, "Upstream image CDN rate limited", retry)
		return
	default:
		s.writeError(w, http.StatusBadGateway, CodeUpstreamUnavailable,
			"Upstream image CDN returned status "+strconv.Itoa(resp.StatusCode), 0)
		return
	}

	w.Header().Set("Content-Type", imageContentType(file))
	w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
	w.Header().Set("ETag", `"`+file+`"`)
	w.Header().Set("X-Oly-Cache", relay.CacheMiss)
	if resp.ContentLength > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(http.StatusOK)

	tmp, err := s.cfg.ImageCache.TempFile()
	if err != nil {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	tmpName := tmp.Name()
	n, copyErr := io.Copy(io.MultiWriter(w, tmp), resp.Body)
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil || (resp.ContentLength >= 0 && n != resp.ContentLength) {
		_ = os.Remove(tmpName)
		return
	}
	_ = s.cfg.ImageCache.Commit(size, file, tmpName, n)
}

func (s *Server) serveImageFile(w http.ResponseWriter, r *http.Request, path, file string) {
	f, err := os.Open(path)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, CodeUpstreamUnavailable, "Cached image is unavailable", 0)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		s.writeError(w, http.StatusBadGateway, CodeUpstreamUnavailable, "Cached image is unavailable", 0)
		return
	}
	w.Header().Set("Content-Type", imageContentType(file))
	w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
	w.Header().Set("ETag", `"`+file+`"`)
	http.ServeContent(w, r, file, info.ModTime(), f)
}

func (s *Server) serveIndex(w http.ResponseWriter) {
	data, err := fs.ReadFile(s.web, "index.html")
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "Portal page unavailable", 0)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Oly-Cache", relay.CacheBypass)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) serveAsset(w http.ResponseWriter, name string) {
	if name != "style.css" && name != "app.js" {
		s.writeError(w, http.StatusNotFound, CodeNotFound, "Asset not found", 0)
		return
	}
	data, err := fs.ReadFile(s.web, name)
	if err != nil {
		s.writeError(w, http.StatusNotFound, CodeNotFound, "Asset not found", 0)
		return
	}
	switch name {
	case "style.css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case "app.js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("X-Oly-Cache", relay.CacheBypass)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) methodNotAllowed(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET")
	s.writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "Only GET is allowed", 0)
}

func (s *Server) writeError(w http.ResponseWriter, status int, code, message string, retryAfter int) {
	if w.Header().Get("X-Oly-Cache") == "" {
		w.Header().Set("X-Oly-Cache", relay.CacheBypass)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	type errBody struct {
		Error struct {
			Code       string `json:"code"`
			Message    string `json:"message"`
			ServerTime int64  `json:"serverTime"`
		} `json:"error"`
	}
	var body errBody
	body.Error.Code = code
	body.Error.Message = message
	body.Error.ServerTime = s.now().Unix()
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) checkRateLimit(r *http.Request, isImage bool) int {
	limiter := s.cfg.APILimiter
	if isImage {
		limiter = s.cfg.IMGLimiter
	}
	if limiter == nil {
		return 0
	}
	keys := []string{"ip:" + s.clientIP(r)}
	if cid := r.Header.Get(auth.HeaderClientID); clientIDRe.MatchString(cid) {
		keys = append(keys, "cid:"+cid)
	}
	retry := 0
	for _, k := range keys {
		ok, ra := limiter.Allow(k)
		if !ok && ra > retry {
			retry = ra
		}
	}
	return retry
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
			return v
		}
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			first, _, _ := strings.Cut(v, ",")
			if first = strings.TrimSpace(first); first != "" {
				return first
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func parseImagePath(path string) (size, file string, ok bool) {
	rest := strings.TrimPrefix(path, "/v1/img/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	size, file = parts[0], parts[1]
	if !imageSizes[size] || !imageFileRe.MatchString(file) {
		return "", "", false
	}
	return size, file, true
}

func imageContentType(file string) string {
	switch {
	case strings.HasSuffix(file, ".png"):
		return "image/png"
	case strings.HasSuffix(file, ".webp"):
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

func requestID(r *http.Request) string {
	if ray := r.Header.Get("CF-Ray"); ray != "" {
		return ray
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}
