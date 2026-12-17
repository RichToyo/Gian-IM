package attachments

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type memoryRepository struct {
	mu      sync.Mutex
	members map[string]bool
	records map[string]Record
}

func (r *memoryRepository) IsMember(_ context.Context, conversationID, memberID string) (bool, error) {
	return r.members[conversationID+"|"+memberID], nil
}
func (r *memoryRepository) Create(_ context.Context, record Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[record.ID] = record
	return nil
}
func (r *memoryRepository) Get(_ context.Context, conversationID, id string) (Record, error) {
	record, ok := r.records[id]
	if !ok || record.ConversationID != conversationID {
		return Record{}, ErrNotFound
	}
	return record, nil
}
func (r *memoryRepository) Bind(_ context.Context, conversationID, uploaderID, messageID string, ids []string) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Record{}
	for _, id := range ids {
		record, ok := r.records[id]
		if !ok || record.ConversationID != conversationID || record.UploaderID != uploaderID {
			return nil, ErrNotFound
		}
		if record.MessageID != nil && *record.MessageID != messageID {
			return nil, ErrConflict
		}
		record.MessageID = &messageID
		r.records[id] = record
		out = append(out, record)
	}
	return out, nil
}
func (r *memoryRepository) ListForMessage(_ context.Context, messageID string) ([]Record, error) {
	out := []Record{}
	for _, record := range r.records {
		if record.MessageID != nil && *record.MessageID == messageID {
			out = append(out, record)
		}
	}
	return out, nil
}
func (r *memoryRepository) DeleteOrphans(_ context.Context, before time.Time) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := []string{}
	for id, record := range r.records {
		if record.MessageID == nil && record.CreatedAt.Before(before) {
			ids = append(ids, id)
			delete(r.records, id)
		}
	}
	return ids, nil
}

func newTestService(t *testing.T) (*Service, *memoryRepository, *time.Time) {
	t.Helper()
	repo := &memoryRepository{members: map[string]bool{"conv|alice": true, "conv|bob": true}, records: map[string]Record{}}
	now := time.Now().UTC()
	service, err := NewService(repo, Options{RootDir: t.TempDir(), MaxBytes: func(context.Context) int64 { return 1024 }, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return service, repo, &now
}

func TestUploadDownloadSafetyAndAuthorization(t *testing.T) {
	service, _, _ := newTestService(t)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 32)...)
	record, err := service.Upload(context.Background(), UploadInput{ConversationID: "conv", UploaderID: "alice", Name: "../../pixel.png", Content: bytes.NewReader(png)})
	if err != nil {
		t.Fatal(err)
	}
	if record.Name != "pixel.png" || record.MIME != "image/png" {
		t.Fatalf("unexpected record: %+v", record)
	}
	if _, _, err := service.Open(context.Background(), "conv", record.ID, "mallory"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member error = %v", err)
	}
	if _, _, err := service.Open(context.Background(), "conv", record.ID, "bob"); err != nil {
		t.Fatalf("member download: %v", err)
	}
	response := httptest.NewRecorder()
	service.ServeHTTP(response, httptest.NewRequest("GET", "/", nil), "conv", record.ID, "bob")
	if response.Header().Get("Content-Disposition")[:6] != "inline" || response.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unsafe image headers: %v", response.Header())
	}
	svg, err := service.Upload(context.Background(), UploadInput{ConversationID: "conv", UploaderID: "alice", Name: "xss.svg", Content: bytes.NewBufferString(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)})
	if !errors.Is(err, ErrInvalid) || svg.ID != "" {
		t.Fatalf("SVG upload error = %v", err)
	}
}

func TestSizeLimitAndOrphanCleanup(t *testing.T) {
	service, repo, now := newTestService(t)
	if _, err := service.Upload(context.Background(), UploadInput{ConversationID: "conv", UploaderID: "alice", Name: "large.txt", Content: bytes.NewReader(bytes.Repeat([]byte{'x'}, 1025))}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("size error = %v", err)
	}
	record, err := service.Upload(context.Background(), UploadInput{ConversationID: "conv", UploaderID: "alice", Name: "note.txt", Content: bytes.NewBufferString("plain text")})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(25 * time.Hour)
	removed, err := service.CleanupOrphans(context.Background(), 24*time.Hour)
	if err != nil || removed != 1 {
		t.Fatalf("cleanup = %d, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(service.root, record.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan blob still exists: %v", err)
	}
	if len(repo.records) != 0 {
		t.Fatal("orphan database record still exists")
	}
}
