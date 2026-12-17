package attachments

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const DefaultMaxBytes int64 = 20 << 20

var (
	ErrNotFound  = errors.New("attachment not found")
	ErrForbidden = errors.New("attachment access forbidden")
	ErrTooLarge  = errors.New("attachment too large")
	ErrInvalid   = errors.New("invalid attachment")
	ErrConflict  = errors.New("attachment already bound")
)

type Record struct {
	ID             string
	ConversationID string
	UploaderID     string
	MessageID      *string
	Name           string
	MIME           string
	Size           int64
	CreatedAt      time.Time
}

type Repository interface {
	IsMember(ctx context.Context, conversationID, memberID string) (bool, error)
	Create(ctx context.Context, record Record) error
	Get(ctx context.Context, conversationID, attachmentID string) (Record, error)
	Bind(ctx context.Context, conversationID, uploaderID, messageID string, ids []string) ([]Record, error)
	ListForMessage(ctx context.Context, messageID string) ([]Record, error)
	DeleteOrphans(ctx context.Context, before time.Time) ([]string, error)
}

type Options struct {
	RootDir  string
	MaxBytes func(context.Context) int64
	Now      func() time.Time
}

type Service struct {
	repo Repository
	root string
	max  func(context.Context) int64
	now  func() time.Time
}

func NewService(repo Repository, opts Options) (*Service, error) {
	if repo == nil {
		return nil, errors.New("attachments: repository is required")
	}
	root, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return nil, err
	}
	if root == string(filepath.Separator) || opts.RootDir == "" {
		return nil, errors.New("attachments: a dedicated root directory is required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if opts.MaxBytes == nil {
		opts.MaxBytes = func(context.Context) int64 { return DefaultMaxBytes }
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Service{repo: repo, root: root, max: opts.MaxBytes, now: opts.Now}, nil
}

type UploadInput struct {
	ConversationID string
	UploaderID     string
	Name           string
	Content        io.Reader
}

func (s *Service) Upload(ctx context.Context, in UploadInput) (Record, error) {
	member, err := s.repo.IsMember(ctx, in.ConversationID, in.UploaderID)
	if err != nil {
		return Record{}, err
	}
	if !member {
		return Record{}, ErrForbidden
	}
	name := strings.TrimSpace(strings.ReplaceAll(filepath.Base(in.Name), "\x00", ""))
	if name == "" || name == "." || !utf8.ValidString(name) || len(name) > 255 {
		return Record{}, fmt.Errorf("%w: invalid filename", ErrInvalid)
	}
	maxBytes := s.max(ctx)
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	attachmentID, err := opaqueID()
	if err != nil {
		return Record{}, err
	}
	path := filepath.Join(s.root, attachmentID)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return Record{}, err
	}
	committed := false
	defer func() {
		_ = f.Close()
		if !committed {
			_ = os.Remove(path)
		}
	}()
	written, err := io.Copy(f, io.LimitReader(in.Content, maxBytes+1))
	if err != nil {
		return Record{}, err
	}
	if written > maxBytes {
		return Record{}, ErrTooLarge
	}
	if written == 0 {
		return Record{}, fmt.Errorf("%w: empty file", ErrInvalid)
	}
	if err := f.Sync(); err != nil {
		return Record{}, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return Record{}, err
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return Record{}, err
	}
	mime := http.DetectContentType(head[:n])
	mime, ok := safeMIME(mime, head[:n])
	if !ok {
		return Record{}, fmt.Errorf("%w: unsafe or unsupported MIME type", ErrInvalid)
	}
	record := Record{ID: attachmentID, ConversationID: in.ConversationID, UploaderID: in.UploaderID, Name: name, MIME: mime, Size: written, CreatedAt: s.now().UTC().Truncate(time.Millisecond)}
	if err := s.repo.Create(ctx, record); err != nil {
		return Record{}, err
	}
	committed = true
	return record, nil
}

func (s *Service) Authorize(ctx context.Context, conversationID, attachmentID, memberID string) (Record, error) {
	if !validOpaqueID(attachmentID) {
		return Record{}, ErrNotFound
	}
	record, err := s.repo.Get(ctx, conversationID, attachmentID)
	if err != nil {
		return Record{}, err
	}
	member, err := s.repo.IsMember(ctx, conversationID, memberID)
	if err != nil {
		return Record{}, err
	}
	if !member && !(record.MessageID == nil && record.UploaderID == memberID) {
		return Record{}, ErrForbidden
	}
	return record, nil
}

func (s *Service) Open(ctx context.Context, conversationID, attachmentID, memberID string) (Record, *os.File, error) {
	record, err := s.Authorize(ctx, conversationID, attachmentID, memberID)
	if err != nil {
		return Record{}, nil, err
	}
	f, err := os.Open(filepath.Join(s.root, record.ID))
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, nil, ErrNotFound
	}
	return record, f, err
}

func (s *Service) Bind(ctx context.Context, conversationID, uploaderID, messageID string, ids []string) ([]Record, error) {
	if len(ids) > 10 {
		return nil, fmt.Errorf("%w: at most 10 attachments per message", ErrInvalid)
	}
	return s.repo.Bind(ctx, conversationID, uploaderID, messageID, ids)
}

func (s *Service) ListForMessage(ctx context.Context, messageID string) ([]Record, error) {
	return s.repo.ListForMessage(ctx, messageID)
}

func (s *Service) CleanupOrphans(ctx context.Context, ttl time.Duration) (int, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	ids, err := s.repo.DeleteOrphans(ctx, s.now().Add(-ttl))
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, id := range ids {
		if !validOpaqueID(id) {
			continue
		}
		if err := os.Remove(filepath.Join(s.root, id)); err == nil || errors.Is(err, os.ErrNotExist) {
			removed++
		}
	}
	return removed, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request, conversationID, attachmentID, memberID string) {
	record, f, err := s.Open(r.Context(), conversationID, attachmentID, memberID)
	if err != nil {
		http.Error(w, http.StatusText(statusFor(err)), statusFor(err))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", record.MIME)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	disposition := "attachment"
	if InlineImage(record.MIME) {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", contentDisposition(disposition, record.Name))
	http.ServeContent(w, r, "", record.CreatedAt, f)
}

func InlineImage(mime string) bool {
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func safeMIME(sniffed string, head []byte) (string, bool) {
	lowerHead := strings.ToLower(string(head))
	if strings.Contains(lowerHead, "<svg") || strings.Contains(lowerHead, "<html") || strings.Contains(lowerHead, "<script") || strings.Contains(lowerHead, "<?xml") {
		return "", false
	}
	if strings.HasPrefix(sniffed, "text/") {
		sniffed = "text/plain"
	}
	switch sniffed {
	case "image/png":
		if len(head) >= 8 && string(head[:8]) == "\x89PNG\r\n\x1a\n" {
			return sniffed, true
		}
	case "image/jpeg":
		if len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff {
			return sniffed, true
		}
	case "image/gif":
		if len(head) >= 6 && (string(head[:6]) == "GIF87a" || string(head[:6]) == "GIF89a") {
			return sniffed, true
		}
	case "image/webp":
		if len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP" {
			return sniffed, true
		}
	case "application/pdf", "application/zip", "application/json", "text/plain", "text/csv",
		"audio/mpeg", "audio/mp4", "audio/ogg", "video/mp4", "video/webm",
		"application/octet-stream":
		return sniffed, true
	}
	return "", false
}

func contentDisposition(kind, name string) string {
	escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\r", "", "\n", "").Replace(name)
	return kind + "; filename=\"" + escaped + "\""
}

func opaqueID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	buf := make([]byte, 36)
	hex.Encode(buf[0:8], raw[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], raw[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], raw[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], raw[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], raw[10:16])
	return string(buf), nil
}

func validOpaqueID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	_, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	return err == nil
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return http.StatusNotFound
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func StatusFor(err error) int { return statusFor(err) }
