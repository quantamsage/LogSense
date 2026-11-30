package web

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"logsense/internal/ingest"
	"logsense/internal/logstore"
)

const (
	uploadsPerPage     = 25
	previewRows        = 20
	parseErrorsPerPage = 50
	// Uploads are processed while the request is open, so they get longer
	// deadlines than the server's defaults.
	uploadDeadline = 15 * time.Minute
	// Room for multipart headers and the CSRF field on top of the file itself.
	multipartOverhead = 1 << 20
)

type uploadFormData struct {
	MaxUploadBytes int64
	Error          string
}

func (s *Server) handleUploadForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "uploads_new.html", "Upload logs", uploadFormData{MaxUploadBytes: s.maxUploadBytes})
}

func (s *Server) uploadFormError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, r, status, "uploads_new.html", "Upload logs", uploadFormData{MaxUploadBytes: s.maxUploadBytes, Error: msg})
}

// handleUpload streams a multipart upload straight into the ingester. The file
// is never written to disk, and the client's filename is only used (after
// sanitizing) as a display name.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r.Context())
	limitMB := s.maxUploadBytes >> 20

	if r.ContentLength > s.maxUploadBytes+multipartOverhead {
		s.uploadFormError(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("The file is larger than the %d MB limit.", limitMB))
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(uploadDeadline))
	_ = rc.SetWriteDeadline(time.Now().Add(uploadDeadline))
	r.Body = http.MaxBytesReader(w, r.Body, s.maxUploadBytes+multipartOverhead)

	mr, err := r.MultipartReader()
	if err != nil {
		s.uploadFormError(w, r, http.StatusBadRequest, "The upload could not be read. Choose a file and try again.")
		return
	}

	verified := !csrfDeferred(r.Context())
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			s.uploadFormError(w, r, http.StatusBadRequest, "Choose a file to upload.")
			return
		}
		if err != nil {
			s.uploadReadError(w, r, err)
			return
		}

		if !verified {
			// The CSRF token must be the first part, before any file data.
			if part.FormName() != csrfField || !s.validUploadToken(r, part) {
				s.renderError(w, r, http.StatusForbidden)
				return
			}
			verified = true
			continue
		}
		if part.FormName() != "file" {
			io.Copy(io.Discard, io.LimitReader(part, 4096)) //nolint:errcheck
			continue
		}
		s.ingestPart(w, r, user.ID, part)
		return
	}
}

func (s *Server) validUploadToken(r *http.Request, part *multipart.Part) bool {
	provided, err := io.ReadAll(io.LimitReader(part, 128))
	expected := csrfTokenFrom(r.Context())
	if err != nil || expected == "" {
		return false
	}
	// The token cookie must have come from the browser (not just been minted
	// for this response) — csrfProtect only stores a validly formatted cookie.
	if c, err := r.Cookie(csrfCookie); err != nil || c.Value != expected {
		return false
	}
	return subtle.ConstantTimeCompare(provided, []byte(expected)) == 1
}

func (s *Server) ingestPart(w http.ResponseWriter, r *http.Request, userID int64, part *multipart.Part) {
	// part.FileName() already drops directories; the ingester sanitizes again.
	filename := part.FileName()
	if filename == "" {
		s.uploadFormError(w, r, http.StatusBadRequest, "Choose a file to upload.")
		return
	}

	res, err := s.ingester.Ingest(r.Context(), userID, filename, part)
	var verr *ingest.ValidationError
	switch {
	case errors.As(err, &verr):
		s.uploadFormError(w, r, http.StatusBadRequest, verr.Error())
		return
	case err != nil && res.UploadID == 0:
		s.uploadReadError(w, r, err)
		return
	case err != nil:
		// The upload record exists and shows the failure.
		s.logger.Error("ingestion failed", "upload_id", res.UploadID, "err", err)
	default:
		s.logger.Info("upload processed", "upload_id", res.UploadID, "status", res.Status,
			"records", res.Total, "failed", res.Failed, "bytes", res.SizeBytes)
	}
	http.Redirect(w, r, "/uploads/"+strconv.FormatInt(res.UploadID, 10), http.StatusSeeOther)
}

func (s *Server) uploadReadError(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		s.uploadFormError(w, r, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("The file is larger than the %d MB limit.", s.maxUploadBytes>>20))
		return
	}
	s.logger.Warn("upload read failed", "err", err)
	s.uploadFormError(w, r, http.StatusBadRequest, "The upload could not be read. Try again.")
}

type uploadListData struct {
	Uploads []logstore.Upload
	Counts  logstore.Counts
	// Deleted is set after a deletion: the number of log entries removed.
	Deleted string
	Pager
}

func (s *Server) handleUploadList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := userFrom(ctx).ID
	page := pageParam(r)
	uploads, err := s.logs.ListUploadsPage(ctx, userID, uploadsPerPage+1, (page-1)*uploadsPerPage)
	var counts logstore.Counts
	if err == nil {
		counts, err = s.logs.UserCounts(ctx, userID)
	}
	if err != nil {
		s.logger.Error("list uploads", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	more := len(uploads) > uploadsPerPage
	if more {
		uploads = uploads[:uploadsPerPage]
	}
	data := uploadListData{Uploads: uploads, Counts: counts, Pager: newPager(r, page, more)}
	if n, err := strconv.ParseInt(r.URL.Query().Get("deleted"), 10, 64); err == nil && n >= 0 {
		data.Deleted = formatNumber(n)
	}
	s.render(w, r, http.StatusOK, "uploads.html", "Upload history", data)
}

type uploadDetailData struct {
	Upload      logstore.Upload
	Preview     []logstore.LogRow
	Errors      []logstore.ParseError
	ErrorsTotal int // stored error details
	Page        int
	Pages       int
	FirstError  int // 1-based index of the first error on this page
	DeleteError string
}

func (s *Server) handleUploadDetail(w http.ResponseWriter, r *http.Request) {
	s.renderUploadDetail(w, r, http.StatusOK, "")
}

// handleDeleteUpload deletes an upload and its log entries. The form must
// carry confirm=yes (a checkbox), so a stray click cannot delete data.
func (s *Server) handleDeleteUpload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	userID := userFrom(r.Context()).ID
	if r.PostFormValue("confirm") != "yes" {
		if _, err := s.logs.GetUpload(r.Context(), userID, id); errors.Is(err, logstore.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound)
			return
		}
		s.renderUploadDetail(w, r, http.StatusBadRequest, "Tick the confirmation box to delete this upload.")
		return
	}
	// Large uploads take a while to remove from the search index.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(uploadDeadline))
	removed, err := s.logs.DeleteUpload(r.Context(), userID, id)
	switch {
	case errors.Is(err, logstore.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound)
		return
	case errors.Is(err, logstore.ErrUploadProcessing):
		s.renderUploadDetail(w, r, http.StatusConflict, err.Error())
		return
	case err != nil:
		s.logger.Error("delete upload", "upload_id", id, "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	s.logger.Info("upload deleted", "upload_id", id, "entries", removed)
	http.Redirect(w, r, "/uploads?deleted="+strconv.FormatInt(removed, 10), http.StatusSeeOther)
}

func (s *Server) renderUploadDetail(w http.ResponseWriter, r *http.Request, status int, deleteError string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	userID := userFrom(r.Context()).ID
	ctx := r.Context()

	upload, err := s.logs.GetUpload(ctx, userID, id)
	if errors.Is(err, logstore.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Error("get upload", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	parseErrors, total, err := s.logs.ParseErrors(ctx, userID, id, parseErrorsPerPage, (page-1)*parseErrorsPerPage)
	if err != nil {
		s.logger.Error("list parse errors", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	preview, err := s.logs.PreviewLogs(ctx, userID, id, previewRows)
	if err != nil {
		s.logger.Error("preview logs", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}

	pages := (total + parseErrorsPerPage - 1) / parseErrorsPerPage
	s.render(w, r, status, "upload_detail.html", upload.Filename, uploadDetailData{
		Upload: upload, Preview: preview, Errors: parseErrors, ErrorsTotal: total,
		Page: page, Pages: pages, FirstError: (page-1)*parseErrorsPerPage + 1, DeleteError: deleteError,
	})
}
