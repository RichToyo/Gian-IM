// Package sdk is Gian's entry point to the shared Go IM domain.
package sdk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
)

type Client interface {
	core.API
	Subscribe(context.Context) (<-chan c.Event, error)
	CanSendOffline(ctx context.Context, convID string) (bool, error)
	UploadAttachment(ctx context.Context, convID, filename string, content io.Reader) (c.AttachmentRef, error)
	DownloadAttachment(ctx context.Context, convID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error)
}

type LocalOptions struct {
	CompanyID     string // Subscription scope, not an authorization boundary.
	LocalHostID   string
	AttachmentDir string // Optional directory for local attachment storage.
}
type local struct {
	*core.Service
	opts LocalOptions
}

// NewLocal wraps a trusted service. The caller owns the SQLite store and
// cancels subscriptions before closing it. This is not a cloud outbox.
func NewLocal(service *core.Service, opts LocalOptions) Client {
	return &local{service, opts}
}

func (l *local) CanSendOffline(ctx context.Context, id string) (bool, error) {
	v, err := l.GetConversation(ctx, id)
	if err != nil {
		return false, err
	}
	if v.CompanyID != l.opts.CompanyID || v.Archived {
		return false, nil
	}
	members, err := l.ListMembers(ctx, id)
	if err != nil {
		return false, err
	}
	return c.IsLocalFallbackEligible(members, l.opts.LocalHostID), nil
}

func (l *local) UploadAttachment(ctx context.Context, convID, filename string, content io.Reader) (c.AttachmentRef, error) {
	if strings.TrimSpace(l.opts.AttachmentDir) == "" {
		return c.AttachmentRef{}, &c.Error{Code: c.Unavailable, Message: "local attachment directory not configured"}
	}
	if _, err := l.GetConversation(ctx, convID); err != nil {
		return c.AttachmentRef{}, err
	}
	name := strings.TrimSpace(filepath.Base(filename))
	if name == "" || name == "." {
		return c.AttachmentRef{}, &c.Error{Code: c.Invalid, Message: "invalid filename"}
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return c.AttachmentRef{}, err
	}
	id := hex.EncodeToString(raw[:])
	dir := filepath.Join(l.opts.AttachmentDir, filepath.Base(convID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return c.AttachmentRef{}, err
	}
	blobPath := filepath.Join(dir, id)
	f, err := os.OpenFile(blobPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return c.AttachmentRef{}, err
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(blobPath)
		}
	}()
	n, err := io.Copy(f, content)
	if err != nil {
		return c.AttachmentRef{}, err
	}
	if n == 0 {
		return c.AttachmentRef{}, &c.Error{Code: c.Invalid, Message: "empty file"}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return c.AttachmentRef{}, err
	}
	head := make([]byte, 512)
	hn, _ := io.ReadFull(f, head)
	ref := c.AttachmentRef{
		ID:          id,
		Name:        name,
		ContentType: http.DetectContentType(head[:hn]),
		Size:        n,
	}
	meta, err := json.Marshal(ref)
	if err != nil {
		return c.AttachmentRef{}, err
	}
	if err := os.WriteFile(blobPath+".json", meta, 0o600); err != nil {
		return c.AttachmentRef{}, err
	}
	ok = true
	return ref, nil
}

func (l *local) DownloadAttachment(ctx context.Context, convID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error) {
	if strings.TrimSpace(l.opts.AttachmentDir) == "" {
		return c.AttachmentRef{}, nil, &c.Error{Code: c.Unavailable, Message: "local attachment directory not configured"}
	}
	if _, err := l.GetConversation(ctx, convID); err != nil {
		return c.AttachmentRef{}, nil, err
	}
	if attachmentID == "" || attachmentID != filepath.Base(attachmentID) || strings.Contains(attachmentID, ".") {
		return c.AttachmentRef{}, nil, &c.Error{Code: c.NotFound, Message: "attachment not found"}
	}
	blobPath := filepath.Join(l.opts.AttachmentDir, filepath.Base(convID), attachmentID)
	metaBytes, err := os.ReadFile(blobPath + ".json")
	if errors.Is(err, os.ErrNotExist) {
		return c.AttachmentRef{}, nil, &c.Error{Code: c.NotFound, Message: "attachment not found"}
	}
	if err != nil {
		return c.AttachmentRef{}, nil, err
	}
	var ref c.AttachmentRef
	if err := json.Unmarshal(metaBytes, &ref); err != nil {
		return c.AttachmentRef{}, nil, err
	}
	f, err := os.Open(blobPath)
	if errors.Is(err, os.ErrNotExist) {
		return c.AttachmentRef{}, nil, &c.Error{Code: c.NotFound, Message: "attachment not found"}
	}
	if err != nil {
		return c.AttachmentRef{}, nil, err
	}
	return ref, f, nil
}

// Subscribe streams new commits through this service, starting at the current
// watermark. Slow readers catch up from the log without blocking writers.
// Cancellation or a store read failure closes the stream; resume with ListEvents.
func (l *local) Subscribe(ctx context.Context) (<-chan c.Event, error) {
	company := l.opts.CompanyID
	if company == "" {
		return nil, &c.Error{Code: c.Invalid, Message: "subscription company required"}
	}
	after, err := l.LatestSeq(ctx, company)
	if err != nil {
		return nil, err
	}
	out := make(chan c.Event)
	go func() {
		defer close(out)
		const page = 64
		for {
			changed := l.Changed()
			batch, err := l.ListEvents(ctx, company, after, page)
			if err != nil {
				return
			}
			for _, e := range batch {
				select {
				case <-ctx.Done():
					return
				case out <- e:
					after = e.Seq
				}
			}
			if len(batch) < page {
				select {
				case <-ctx.Done():
					return
				case <-changed:
				}
			}
		}
	}()
	return out, nil
}
