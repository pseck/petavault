package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"petavault/internal/provision"
	"petavault/internal/s3api"
	"petavault/internal/storage"
	"petavault/internal/webui"
)

// Server exposes the Web Drive UI, Storage Ops REST API, public share links, and embedded S3 endpoint.
type Server struct {
	engine   *storage.Engine
	s3       *s3api.Handler
	s3Addr   string
	staticFS http.Handler
	mux      *http.ServeMux
}

// New creates a unified HTTP server backed by engine.
func New(engine *storage.Engine, s3Addr string) *Server {
	s := &Server{
		engine:   engine,
		s3:       s3api.NewHandler(engine),
		s3Addr:   s3Addr,
		staticFS: http.FileServer(http.FS(webui.StaticFS())),
		mux:      http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Powered-By", "PetaVault")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) S3Handler() http.Handler {
	return s.s3
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/api/v1/stats", s.handleStats)
	s.mux.HandleFunc("/api/v1/buckets", s.handleBuckets)
	s.mux.HandleFunc("/api/v1/buckets/", s.handleBucketByName)
	s.mux.HandleFunc("/api/v1/objects/", s.handleObjects)
	s.mux.HandleFunc("/api/v1/upload/", s.handleUpload)
	s.mux.HandleFunc("/api/v1/volumes", s.handleVolumes)
	s.mux.HandleFunc("/api/v1/volumes/", s.handleVolumeAction)
	s.mux.HandleFunc("/api/v1/pool/scrub", s.handleScrub)
	s.mux.HandleFunc("/api/v1/pool/heal", s.handleHeal)
	s.mux.HandleFunc("/api/v1/plan", s.handlePlan)
	s.mux.HandleFunc("/api/v1/shares", s.handleShares)
	s.mux.HandleFunc("/api/v1/shares/", s.handleShareByToken)
	s.mux.HandleFunc("/api/v1/events", s.handleEvents)
	s.mux.HandleFunc("/share/", s.handlePublicShare)
	s.mux.Handle("/s3/", http.StripPrefix("/s3", s.s3))
	s.mux.Handle("/", s.staticFS)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) s3EndpointURL(r *http.Request) string {
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	if idx := strings.LastIndex(host, ":"); idx >= 0 {
		host = host[:idx]
	}
	port := s.s3Addr
	if strings.HasPrefix(port, ":") {
		return fmt.Sprintf("http://%s%s", host, port)
	}
	if port != "" {
		return "http://" + port
	}
	return fmt.Sprintf("http://%s/s3", r.Host)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	cfg := s.engine.Config()
	writeJSON(w, http.StatusOK, map[string]any{
		"stats": s.engine.Stats(),
		"s3": map[string]any{
			"endpoint_url":    s.s3EndpointURL(r),
			"access_key":      cfg.AccessKey,
			"secret_key":      cfg.SecretKey,
			"require_s3_auth": cfg.RequireS3Auth,
		},
	})
}

func (s *Server) handleBuckets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.engine.ListBuckets())
	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		b, err := s.engine.CreateBucket(strings.TrimSpace(body.Name))
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, storage.ErrBucketExists) {
				status = http.StatusConflict
			}
			writeErr(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, b)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleBucketByName(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/v1/buckets/")
	name = strings.Trim(name, "/")
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	force := r.URL.Query().Get("force") == "true"
	if err := s.engine.DeleteBucket(name, force); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, storage.ErrBucketNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, storage.ErrBucketNotEmpty) {
			status = http.StatusConflict
		}
		writeErr(w, status, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleObjects(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/objects/")
	parts := strings.SplitN(rest, "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	// List objects in bucket
	if key == "" {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		q := r.URL.Query()
		objs, prefixes, err := s.engine.ListObjects(bucket, q.Get("prefix"), q.Get("delimiter"), 2000)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"bucket":   bucket,
			"prefix":   q.Get("prefix"),
			"objects":  objs,
			"prefixes": prefixes,
		})
		return
	}

	switch r.Method {
	case http.MethodGet:
		obj, err := s.engine.HeadObject(bucket, key)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		w.Header().Set("Content-Type", obj.ContentType)
		w.Header().Set("Content-Length", strconv.FormatUint(obj.Size, 10))
		w.Header().Set("ETag", fmt.Sprintf("%q", obj.ETag))
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(obj.Key)))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = s.engine.GetObject(bucket, key, w)
	case http.MethodPut:
		obj, err := s.engine.PutObject(bucket, key, r.Header.Get("Content-Type"), r.Body, nil)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, obj)
	case http.MethodDelete:
		if err := s.engine.DeleteObject(bucket, key); err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	bucket := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/upload/"), "/")
	if bucket == "" {
		writeErr(w, http.StatusBadRequest, "bucket name required")
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("multipart parse failed: %v", err))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing form field 'file'")
		return
	}
	defer file.Close()

	key := strings.TrimSpace(r.FormValue("key"))
	if key == "" {
		key = header.Filename
	}
	ct := header.Header.Get("Content-Type")
	obj, err := s.engine.PutObject(bucket, key, ct, file, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, obj)
}

func (s *Server) handleVolumes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Path    string `json:"path"`
		QuotaGB uint64 `json:"quota_gb"`
		Tier    string `json:"tier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	vol, err := s.engine.AddVolume(body.Path, body.QuotaGB, body.Tier)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, vol)
}

func (s *Server) handleVolumeAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/volumes/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		writeErr(w, http.StatusNotFound, "invalid volume action path")
		return
	}
	volID, action := parts[0], parts[1]

	switch action {
	case "status":
		var body struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if err := s.engine.SetVolumeStatus(volID, body.Status); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"volume_id": volID, "status": body.Status})
	case "bitrot":
		msg, err := s.engine.SimulateBitRot(volID)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"message": msg})
	default:
		writeErr(w, http.StatusNotFound, "unknown volume action")
	}
}

func (s *Server) handleScrub(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rep, err := s.engine.Scrub()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleHeal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rep, err := s.engine.Heal()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in provision.PlanInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	plan := provision.BuildPlan(in)
	writeJSON(w, http.StatusOK, map[string]any{
		"plan":             plan,
		"provision_script": provision.RenderProvisionScript(plan),
		"systemd_unit":     provision.RenderSystemdUnit(plan),
		"docker_compose":   provision.RenderDockerCompose(plan),
		"nginx_config":     provision.RenderNginxConfig(),
	})
}

func (s *Server) handleShares(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.engine.ListShareLinks())
	case http.MethodPost:
		var body struct {
			Bucket   string `json:"bucket"`
			Key      string `json:"key"`
			TTLHours int    `json:"ttl_hours"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if body.TTLHours <= 0 {
			body.TTLHours = 24
		}
		link, err := s.engine.CreateShareLink(body.Bucket, body.Key, time.Duration(body.TTLHours)*time.Hour)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, link)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleShareByToken(w http.ResponseWriter, r *http.Request) {
	token := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/shares/"), "/")
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := s.engine.DeleteShareLink(token); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePublicShare(w http.ResponseWriter, r *http.Request) {
	token := strings.Trim(strings.TrimPrefix(r.URL.Path, "/share/"), "/")
	link, err := s.engine.ResolveShareLink(token)
	if err != nil {
		http.Error(w, "Share link not found or expired", http.StatusNotFound)
		return
	}
	obj, err := s.engine.HeadObject(link.Bucket, link.Key)
	if err != nil {
		http.Error(w, "Shared object no longer exists", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", obj.ContentType)
	w.Header().Set("Content-Length", strconv.FormatUint(obj.Size, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(obj.Key)))
	w.WriteHeader(http.StatusOK)
	_, _ = s.engine.GetObject(link.Bucket, link.Key, w)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Events(100))
}
