package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/redis/go-redis/v9"
)

const maxAttachment = 10 << 20 // 10 MiB

// Routes:
//
//	GET   /healthz                  state of every dependency
//	POST  /tasks                    create          {"title": "..."}
//	GET   /tasks/{id}               read (Redis cache, X-Cache: HIT|MISS)
//	PATCH /tasks/{id}               update          {"done": true}
//	PUT   /tasks/{id}/attachment    upload to S3
//	GET   /tasks/{id}/attachment    download from S3
//
// Writes need "Authorization: Bearer <token>", the token stored in Vault.
func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.handleHealth)
	mux.HandleFunc("POST /tasks", a.auth(a.handleCreate))
	mux.HandleFunc("GET /tasks/{id}", a.handleGet)
	mux.HandleFunc("PATCH /tasks/{id}", a.auth(a.handleUpdate))
	mux.HandleFunc("PUT /tasks/{id}/attachment", a.auth(a.handleUpload))
	mux.HandleFunc("GET /tasks/{id}/attachment", a.handleDownload)
	return mux
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !isBearer || subtle.ConstantTimeCompare([]byte(got), []byte(a.apiToken)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		next(w, r)
	}
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	status := a.health(r.Context())
	code := http.StatusOK
	for _, s := range status {
		if s != "ok" {
			code = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, code, status)
}

func (a *App) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Title) == "" {
		writeError(w, http.StatusBadRequest, `body must be {"title": "<non-empty>"}`)
		return
	}
	t, err := createTask(r.Context(), a.db, body.Title)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

func (a *App) handleGet(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	if cached, err := a.cache.Get(r.Context(), cacheKey(id)).Bytes(); err == nil {
		w.Header().Set("X-Cache", "HIT")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(cached)
		return
	} else if !errors.Is(err, redis.Nil) {
		log.Printf("cache read for task %d: %v", id, err) // serve from the database
	}

	t, err := getTask(r.Context(), a.db, id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	if data, err := json.Marshal(t); err == nil {
		if err := a.cache.Set(r.Context(), cacheKey(id), data, a.cacheTTL).Err(); err != nil {
			log.Printf("cache write for task %d: %v", id, err)
		}
	}
	w.Header().Set("X-Cache", "MISS")
	writeJSON(w, http.StatusOK, t)
}

func (a *App) handleUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	var body struct {
		Done *bool `json:"done"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Done == nil {
		writeError(w, http.StatusBadRequest, `body must be {"done": true|false}`)
		return
	}
	t, err := setDone(r.Context(), a.db, id, *body.Done)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	if err := a.cache.Del(r.Context(), cacheKey(id)).Err(); err != nil {
		internalError(w, fmt.Errorf("invalidating cache: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	if _, err := getTask(r.Context(), a.db, id); errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	} else if err != nil {
		internalError(w, err)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAttachment))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "attachment larger than 10 MiB")
		return
	}
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	_, err = a.s3.PutObject(r.Context(), &s3.PutObjectInput{
		Bucket:      aws.String(a.bucket),
		Key:         aws.String(attachmentKey(id)),
		Body:        bytes.NewReader(data),
		ContentType: aws.String(contentType),
	})
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task_id": id, "key": attachmentKey(id), "size": len(data)})
}

func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	obj, err := a.s3.GetObject(r.Context(), &s3.GetObjectInput{
		Bucket: aws.String(a.bucket),
		Key:    aws.String(attachmentKey(id)),
	})
	var noKey *s3types.NoSuchKey
	if errors.As(err, &noKey) {
		writeError(w, http.StatusNotFound, "task has no attachment")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	defer func() { _ = obj.Body.Close() }()
	if obj.ContentType != nil {
		w.Header().Set("Content-Type", *obj.ContentType)
	}
	_, _ = io.Copy(w, obj.Body)
}

func taskID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "task id must be a positive integer")
		return 0, false
	}
	return id, true
}

func cacheKey(id int64) string      { return fmt.Sprintf("task:%d", id) }
func attachmentKey(id int64) string { return fmt.Sprintf("tasks/%d/attachment", id) }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func internalError(w http.ResponseWriter, err error) {
	log.Printf("internal error: %v", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}
