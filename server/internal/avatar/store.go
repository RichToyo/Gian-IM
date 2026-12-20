package avatar

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const (
	// MaxAvatarBytes is the maximum decoded image size allowed for member avatars (2 MiB).
	MaxAvatarBytes = 2 * 1024 * 1024
)

var (
	ErrInvalidMemberID    = errors.New("invalid member id")
	ErrInvalidDataURL     = errors.New("invalid avatar data url")
	ErrUnsupportedType    = errors.New("unsupported avatar image type")
	ErrAvatarTooLarge     = errors.New("avatar exceeds maximum size")
)

var allowedExtensions = []string{".png", ".jpg", ".webp", ".gif"}

// StoredAvatar represents a validated avatar image ready to be served.
type StoredAvatar struct {
	Data        []byte
	ContentType string
	ETag        string
	Path        string
}

// Store manages disk-backed member avatars under a single directory (typically <attachment_root>/avatars).
type Store struct {
	dir string
}

// NewStore returns a disk-backed avatar store rooted at dir, or nil when dir is blank.
func NewStore(dir string) *Store {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil
	}
	return &Store{dir: filepath.Clean(trimmed)}
}

// Dir returns the root directory of the avatar store.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// AdminAvatarPath returns the authenticated Admin Console URL for a member's avatar.
func AdminAvatarPath(memberID string) string {
	return "/v1/web/admin/members/" + memberID + "/avatar"
}

// SanitizeMemberID validates that memberID is safe to use as a flat filename stem without path traversal.
func SanitizeMemberID(memberID string) (string, error) {
	id := strings.TrimSpace(memberID)
	if id == "" || len(id) > 128 {
		return "", ErrInvalidMemberID
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' {
			return "", ErrInvalidMemberID
		}
	}
	return id, nil
}

// DetectImageMIME inspects magic bytes and returns the canonical MIME type and file extension.
func DetectImageMIME(data []byte) (string, string, error) {
	if len(data) == 0 {
		return "", "", ErrUnsupportedType
	}
	if len(data) > MaxAvatarBytes {
		return "", "", ErrAvatarTooLarge
	}
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png", ".png", nil
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg", ".jpg", nil
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "image/gif", ".gif", nil
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", ".webp", nil
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png":
		return "image/png", ".png", nil
	case "image/jpeg":
		return "image/jpeg", ".jpg", nil
	case "image/gif":
		return "image/gif", ".gif", nil
	case "image/webp":
		return "image/webp", ".webp", nil
	default:
		return "", "", ErrUnsupportedType
	}
}

func normalizeDeclaredMIME(raw string) string {
	mime := strings.ToLower(strings.TrimSpace(raw))
	if semi := strings.IndexByte(mime, ';'); semi >= 0 {
		mime = strings.TrimSpace(mime[:semi])
	}
	if mime == "image/jpg" {
		return "image/jpeg"
	}
	return mime
}

// DecodeDataURL parses and validates a base64 image data URL against size and magic-byte rules.
func DecodeDataURL(dataURL string) ([]byte, string, error) {
	trimmed := strings.TrimSpace(dataURL)
	if len(trimmed) < len("data:image/png;base64,") {
		return nil, "", ErrInvalidDataURL
	}
	if !strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return nil, "", ErrInvalidDataURL
	}
	comma := strings.IndexByte(trimmed, ',')
	if comma <= 5 {
		return nil, "", ErrInvalidDataURL
	}
	header := trimmed[5:comma]
	payload := strings.TrimSpace(trimmed[comma+1:])
	if payload == "" {
		return nil, "", ErrInvalidDataURL
	}
	headerLower := strings.ToLower(header)
	if !strings.Contains(headerLower, ";base64") {
		return nil, "", ErrInvalidDataURL
	}
	declaredMIME := normalizeDeclaredMIME(header)
	switch declaredMIME {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return nil, "", ErrUnsupportedType
	}
	// Reject obviously oversized payloads before base64 decoding.
	maxEncodedLen := base64.StdEncoding.EncodedLen(MaxAvatarBytes) + 1024
	if len(payload) > maxEncodedLen {
		return nil, "", ErrAvatarTooLarge
	}
	// Strip any embedded whitespace/newlines that some encoders emit.
	cleanPayload := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, payload)
	decoded, err := base64.StdEncoding.DecodeString(cleanPayload)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(cleanPayload)
		if err != nil {
			return nil, "", ErrInvalidDataURL
		}
	}
	if len(decoded) > MaxAvatarBytes {
		return nil, "", ErrAvatarTooLarge
	}
	detectedMIME, _, err := DetectImageMIME(decoded)
	if err != nil {
		return nil, "", err
	}
	if detectedMIME != declaredMIME {
		return nil, "", ErrUnsupportedType
	}
	return decoded, detectedMIME, nil
}

// ExtractLookDataURL returns metadata.look.dataUrl when it represents an image avatar.
// The second return value indicates whether look.kind is explicitly "letter" (no image).
func ExtractLookDataURL(metadata json.RawMessage) (string, bool) {
	if len(bytes.TrimSpace(metadata)) == 0 {
		return "", false
	}
	var obj struct {
		Look *struct {
			Kind    string `json:"kind"`
			DataURL string `json:"dataUrl"`
		} `json:"look"`
	}
	if err := json.Unmarshal(metadata, &obj); err != nil || obj.Look == nil {
		return "", false
	}
	kind := strings.ToLower(strings.TrimSpace(obj.Look.Kind))
	if kind == "letter" {
		return "", true
	}
	dataURL := strings.TrimSpace(obj.Look.DataURL)
	if dataURL == "" {
		return "", false
	}
	if kind != "" && kind != "image" {
		return "", false
	}
	return dataURL, false
}

// ComputeETag returns the hex-encoded SHA-256 digest for avatar bytes.
func ComputeETag(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Has reports whether a disk-backed avatar file currently exists for memberID.
func (s *Store) Has(memberID string) bool {
	if s == nil {
		return false
	}
	safeID, err := SanitizeMemberID(memberID)
	if err != nil {
		return false
	}
	for _, ext := range allowedExtensions {
		info, err := os.Stat(filepath.Join(s.dir, safeID+ext))
		if err == nil && !info.IsDir() && info.Size() > 0 && info.Size() <= MaxAvatarBytes {
			return true
		}
	}
	return false
}

// Save validates and atomically persists an avatar image for memberID.
func (s *Store) Save(memberID string, data []byte) (StoredAvatar, error) {
	if s == nil {
		return StoredAvatar{}, errors.New("avatar store is not configured")
	}
	safeID, err := SanitizeMemberID(memberID)
	if err != nil {
		return StoredAvatar{}, err
	}
	mime, ext, err := DetectImageMIME(data)
	if err != nil {
		return StoredAvatar{}, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return StoredAvatar{}, fmt.Errorf("create avatar directory: %w", err)
	}
	targetPath := filepath.Join(s.dir, safeID+ext)
	tmp, err := os.CreateTemp(s.dir, ".avatar-*")
	if err != nil {
		return StoredAvatar{}, fmt.Errorf("create temp avatar file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return StoredAvatar{}, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return StoredAvatar{}, err
	}
	if err := tmp.Close(); err != nil {
		return StoredAvatar{}, err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return StoredAvatar{}, fmt.Errorf("rename avatar file: %w", err)
	}
	cleanup = false

	// Remove any stale files for the same member with a different image extension.
	for _, otherExt := range allowedExtensions {
		if otherExt == ext {
			continue
		}
		_ = os.Remove(filepath.Join(s.dir, safeID+otherExt))
	}

	return StoredAvatar{
		Data:        data,
		ContentType: mime,
		ETag:        ComputeETag(data),
		Path:        targetPath,
	}, nil
}

// Delete removes any cached disk avatar files for memberID.
func (s *Store) Delete(memberID string) error {
	if s == nil {
		return nil
	}
	safeID, err := SanitizeMemberID(memberID)
	if err != nil {
		return err
	}
	for _, ext := range allowedExtensions {
		if err := os.Remove(filepath.Join(s.dir, safeID+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Load reads and validates a member's avatar from disk if present.
func (s *Store) Load(memberID string) (StoredAvatar, bool, error) {
	if s == nil {
		return StoredAvatar{}, false, nil
	}
	safeID, err := SanitizeMemberID(memberID)
	if err != nil {
		return StoredAvatar{}, false, err
	}
	for _, ext := range allowedExtensions {
		path := filepath.Join(s.dir, safeID+ext)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return StoredAvatar{}, false, err
		}
		if info.IsDir() || info.Size() <= 0 || info.Size() > MaxAvatarBytes {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return StoredAvatar{}, false, err
		}
		mime, _, err := DetectImageMIME(data)
		if err != nil {
			continue
		}
		return StoredAvatar{
			Data:        data,
			ContentType: mime,
			ETag:        ComputeETag(data),
			Path:        path,
		}, true, nil
	}
	return StoredAvatar{}, false, nil
}

// SyncFromMetadata extracts metadata.look.dataUrl and persists it to disk if new or changed.
func (s *Store) SyncFromMetadata(memberID string, metadata json.RawMessage) (StoredAvatar, bool, error) {
	if s == nil {
		return StoredAvatar{}, false, nil
	}
	if _, err := SanitizeMemberID(memberID); err != nil {
		return StoredAvatar{}, false, err
	}
	dataURL, isLetter := ExtractLookDataURL(metadata)
	if isLetter {
		_ = s.Delete(memberID)
		return StoredAvatar{}, false, nil
	}
	if dataURL == "" {
		return StoredAvatar{}, false, nil
	}
	decoded, mime, err := DecodeDataURL(dataURL)
	if err != nil {
		return StoredAvatar{}, false, err
	}
	etag := ComputeETag(decoded)
	if existing, ok, err := s.Load(memberID); err == nil && ok && existing.ETag == etag && existing.ContentType == mime {
		return existing, true, nil
	}
	saved, err := s.Save(memberID, decoded)
	if err != nil {
		return StoredAvatar{}, false, err
	}
	return saved, true, nil
}

// EnsureFromSource resolves a member's avatar from disk, lazily extracting and caching
// metadata.look.dataUrl (or a data:image/... / local disk key in avatarURL) when missing or updated.
func (s *Store) EnsureFromSource(memberID string, metadata json.RawMessage, avatarURL *string) (StoredAvatar, bool, error) {
	if _, err := SanitizeMemberID(memberID); err != nil {
		return StoredAvatar{}, false, err
	}
	// 1. Prefer metadata.look.dataUrl if present (keeps disk cache fresh when Desktop updates look.dataUrl).
	if dataURL, isLetter := ExtractLookDataURL(metadata); !isLetter && dataURL != "" {
		decoded, mime, err := DecodeDataURL(dataURL)
		if err == nil {
			etag := ComputeETag(decoded)
			if s != nil {
				if existing, ok, loadErr := s.Load(memberID); loadErr == nil && ok && existing.ETag == etag && existing.ContentType == mime {
					return existing, true, nil
				}
				if saved, saveErr := s.Save(memberID, decoded); saveErr == nil {
					return saved, true, nil
				}
			}
			return StoredAvatar{
				Data:        decoded,
				ContentType: mime,
				ETag:        etag,
			}, true, nil
		}
	}

	// 2. Fall back to existing disk file for memberID.
	if s != nil {
		if existing, ok, err := s.Load(memberID); err == nil && ok {
			return existing, true, nil
		}
	}

	// 3. Fall back to avatarURL if it is a valid data:image/... URL or a safe local file key inside the avatar dir.
	if avatarURL != nil {
		raw := strings.TrimSpace(*avatarURL)
		if strings.HasPrefix(strings.ToLower(raw), "data:image/") {
			if decoded, mime, err := DecodeDataURL(raw); err == nil {
				if s != nil {
					if saved, saveErr := s.Save(memberID, decoded); saveErr == nil {
						return saved, true, nil
					}
				}
				return StoredAvatar{
					Data:        decoded,
					ContentType: mime,
					ETag:        ComputeETag(decoded),
				}, true, nil
			}
		} else if s != nil && raw != "" {
			if av, ok := s.loadSafeLocalKey(raw); ok {
				return av, true, nil
			}
		}
	}

	return StoredAvatar{}, false, nil
}

func (s *Store) loadSafeLocalKey(key string) (StoredAvatar, bool) {
	if s == nil || key == "" {
		return StoredAvatar{}, false
	}
	if strings.Contains(key, "/") || strings.Contains(key, "\\") || strings.Contains(key, "..") || strings.HasPrefix(key, ".") {
		return StoredAvatar{}, false
	}
	if key != filepath.Base(key) {
		return StoredAvatar{}, false
	}
	ext := strings.ToLower(filepath.Ext(key))
	validExt := false
	for _, allowed := range allowedExtensions {
		if ext == allowed {
			validExt = true
			break
		}
	}
	if !validExt {
		return StoredAvatar{}, false
	}
	stem := strings.TrimSuffix(key, filepath.Ext(key))
	if _, err := SanitizeMemberID(stem); err != nil {
		return StoredAvatar{}, false
	}
	path := filepath.Join(s.dir, key)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > MaxAvatarBytes {
		return StoredAvatar{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return StoredAvatar{}, false
	}
	mime, _, err := DetectImageMIME(data)
	if err != nil {
		return StoredAvatar{}, false
	}
	return StoredAvatar{
		Data:        data,
		ContentType: mime,
		ETag:        ComputeETag(data),
		Path:        path,
	}, true
}
