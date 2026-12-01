package api

import (
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
)

const fileMultipartMemory = 32 << 10

func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	collection := r.PathValue("name")
	recordID := r.PathValue("id")
	p, _ := authn.FromContext(r.Context())
	if _, err := s.authorizeFile(r, collection, recordID, schema.ActionUpdate, p); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := r.ParseMultipartForm(fileMultipartMemory); err != nil {
		s.writeError(w, r, apperr.E("files.upload", apperr.CodeValidation, "invalid multipart body", err))
		return
	}
	fh, header, err := r.FormFile("file")
	if err != nil {
		s.writeError(w, r, apperr.E("files.upload", apperr.CodeValidation, "file part is required", err))
		return
	}
	defer fh.Close()
	if header.Size > s.cfg.MaxBodyBytes {
		s.writeError(w, r, apperr.E("files.upload", apperr.CodeValidation, "request body too large", nil))
		return
	}

	file, err := s.files.Upload(r.Context(), files.UploadRequest{
		Collection: collection,
		RecordID:   recordID,
		Bucket:     r.FormValue("bucket"),
		Filename:   header.Filename,
		Content:    fh,
		UploadedBy: fileActor(p),
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, file)
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	collection := r.PathValue("name")
	recordID := r.PathValue("id")
	p, _ := authn.FromContext(r.Context())
	if _, err := s.authorizeFile(r, collection, recordID, schema.ActionRead, p); err != nil {
		s.writeError(w, r, err)
		return
	}
	files, err := s.files.List(r.Context(), collection, recordID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	file, err := s.files.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	p, _ := authn.FromContext(r.Context())
	if _, err := s.authorizeFile(r, file.Collection, file.RecordID, schema.ActionRead, p); err != nil {
		s.writeError(w, r, err)
		return
	}
	blob, ctype, err := s.files.Open(r.Context(), file.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer blob.Close()

	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": file.OriginalName,
	}))
	http.ServeContent(w, r, file.OriginalName, time.UnixMilli(file.CreatedAt), blob)
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	file, err := s.files.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	p, _ := authn.FromContext(r.Context())
	if _, err := s.authorizeFile(r, file.Collection, file.RecordID, schema.ActionUpdate, p); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.files.Delete(r.Context(), file.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// authorizeFile requires the caller to pass the same policy as the owning
// record. File metadata never grants access by itself.
func (s *Server) authorizeFile(r *http.Request, collection, recordID string, action schema.Action, p Principal) (map[string]any, error) {
	t, ok := s.schema.Table(collection)
	if !ok {
		return nil, apperr.E("files.authorize", apperr.CodeNotFound, "collection not found", nil)
	}
	rec, err := s.query.Get(r.Context(), query.GetRequest{
		Collection: collection,
		ID:         recordID,
	})
	if err != nil {
		return nil, err
	}
	// Superusers manage the panel itself and already bypass record policies in
	// the admin API, so file access follows the same rule.
	if p.Role == "admin" || p.Role == "superuser" {
		return rec, nil
	}
	if s.policy == nil {
		return nil, apperr.E("files.authorize", apperr.CodeInternal, "policy is not configured", nil)
	}
	if action == schema.ActionRead {
		allowed, err := s.policy.CanRead(t, p, rec)
		if err != nil {
			return nil, policyError("policy.read", err)
		}
		if !allowed {
			return nil, apperr.E("files.authorize", apperr.CodeNotFound, "record not found", nil)
		}
		return rec, nil
	}
	if err := s.policy.AuthorizeWrite(action, t, p, rec, map[string]any{}, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func fileActor(p Principal) string {
	if p.ID != "" {
		return p.ID
	}
	return p.KeyID
}
