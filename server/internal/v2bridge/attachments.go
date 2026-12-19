package v2bridge

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/server/internal/attachments"
)

type companyCtxKey struct{}

const v2AttachmentSchema = `CREATE TABLE IF NOT EXISTS im_v2_attachments (
 id VARBINARY(255) PRIMARY KEY,
 conv VARBINARY(255) NOT NULL,
 uploader VARBINARY(255) NOT NULL,
 name VARCHAR(255) NOT NULL,
 mime VARCHAR(128) NOT NULL,
 size_bytes BIGINT NOT NULL,
 created_at DATETIME(3) NOT NULL,
 INDEX idx_im_v2_attachments_conv (conv, id),
 FOREIGN KEY (conv) REFERENCES im_v2_conversations(id) ON DELETE CASCADE
) ENGINE=InnoDB`

type v2AttachmentRepo struct {
	db *sql.DB
}

func (r *v2AttachmentRepo) IsMember(ctx context.Context, conversationID, _ string) (bool, error) {
	// httpapi enforces VisibleActors membership before invoking AttachmentStore;
	// verify the V2 conversation exists here.
	var one int
	err := r.db.QueryRowContext(ctx, "SELECT 1 FROM im_v2_conversations WHERE id = ?", conversationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (r *v2AttachmentRepo) Create(ctx context.Context, a attachments.Record) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO im_v2_attachments
		(id, conv, uploader, name, mime, size_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.ConversationID, a.UploaderID, a.Name, a.MIME, a.Size, a.CreatedAt)
	return err
}

func (r *v2AttachmentRepo) Get(ctx context.Context, conversationID, attachmentID string) (attachments.Record, error) {
	var a attachments.Record
	err := r.db.QueryRowContext(ctx, `SELECT id, conv, uploader, name, mime, size_bytes, created_at
		FROM im_v2_attachments WHERE id = ? AND conv = ?`, attachmentID, conversationID).Scan(
		&a.ID, &a.ConversationID, &a.UploaderID, &a.Name, &a.MIME, &a.Size, &a.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return attachments.Record{}, attachments.ErrNotFound
	}
	return a, err
}

func (r *v2AttachmentRepo) Bind(context.Context, string, string, string, []string) ([]attachments.Record, error) {
	return nil, nil
}

func (r *v2AttachmentRepo) ListForMessage(context.Context, string) ([]attachments.Record, error) {
	return nil, nil
}

func (r *v2AttachmentRepo) DeleteOrphans(context.Context, time.Time) ([]string, error) {
	return nil, nil
}

type v2AttachmentStore struct {
	svc *attachments.Service
}

func newV2AttachmentStore(ctx context.Context, db *sql.DB, rootDir string, maxBytes func(ctx context.Context, companyID string) int64, migrate bool) (*v2AttachmentStore, error) {
	if migrate {
		if _, err := db.ExecContext(ctx, v2AttachmentSchema); err != nil {
			return nil, err
		}
	}
	svc, err := attachments.NewService(&v2AttachmentRepo{db: db}, attachments.Options{
		RootDir: rootDir,
		MaxBytes: func(ctx context.Context) int64 {
			if maxBytes != nil {
				companyID, _ := ctx.Value(companyCtxKey{}).(string)
				if n := maxBytes(ctx, companyID); n > 0 {
					return n
				}
			}
			return attachments.DefaultMaxBytes
		},
	})
	if err != nil {
		return nil, err
	}
	return &v2AttachmentStore{svc: svc}, nil
}

func (s *v2AttachmentStore) Upload(ctx context.Context, companyID, conversationID, uploaderID, filename string, content io.Reader) (c.AttachmentRef, error) {
	ctx = context.WithValue(ctx, companyCtxKey{}, companyID)
	rec, err := s.svc.Upload(ctx, attachments.UploadInput{
		ConversationID: conversationID,
		UploaderID:     uploaderID,
		Name:           filename,
		Content:        content,
	})
	if err != nil {
		return c.AttachmentRef{}, mapAttachmentErr(err)
	}
	return c.AttachmentRef{
		ID:          rec.ID,
		Name:        rec.Name,
		ContentType: rec.MIME,
		Size:        rec.Size,
	}, nil
}

func (s *v2AttachmentStore) Open(ctx context.Context, companyID, conversationID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error) {
	ctx = context.WithValue(ctx, companyCtxKey{}, companyID)
	rec, f, err := s.svc.Open(ctx, conversationID, attachmentID, "")
	if err != nil {
		return c.AttachmentRef{}, nil, mapAttachmentErr(err)
	}
	return c.AttachmentRef{
		ID:          rec.ID,
		Name:        rec.Name,
		ContentType: rec.MIME,
		Size:        rec.Size,
	}, f, nil
}

func mapAttachmentErr(err error) error {
	switch {
	case errors.Is(err, attachments.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return &c.Error{Code: c.NotFound, Message: "attachment not found"}
	case errors.Is(err, attachments.ErrForbidden):
		return &c.Error{Code: c.Forbidden, Message: "attachment access denied"}
	case errors.Is(err, attachments.ErrTooLarge):
		return &c.Error{Code: c.Invalid, Message: "attachment exceeds maximum size"}
	case errors.Is(err, attachments.ErrInvalid):
		return &c.Error{Code: c.Invalid, Message: err.Error()}
	case errors.Is(err, attachments.ErrConflict):
		return &c.Error{Code: c.Conflict, Message: "attachment conflict"}
	default:
		return &c.Error{Code: c.Internal, Message: "attachment storage error"}
	}
}
