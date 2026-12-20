package avatar

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makePNGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeJPEGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeGIFBytes(t *testing.T) []byte {
	t.Helper()
	pal := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, pal, nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func makeMinimalWebPBytes() []byte {
	// Minimal 12-byte RIFF/WEBP header + VP8 chunk header.
	return []byte{'R', 'I', 'F', 'F', 0x10, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' ', 0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
}

func TestSanitizeMemberIDRejectsTraversal(t *testing.T) {
	valid := []string{"mem_01MA1Y09", "bot-123_abc", "ABC123"}
	for _, id := range valid {
		if got, err := SanitizeMemberID(id); err != nil || got != id {
			t.Fatalf("expected valid id %q, got %q err=%v", id, got, err)
		}
	}
	invalid := []string{"", "   ", "../etc/passwd", "..", ".", ".hidden", "a/b", `a\b`, "mem 1", "mem.png", strings.Repeat("a", 129)}
	for _, id := range invalid {
		if _, err := SanitizeMemberID(id); err == nil {
			t.Fatalf("expected error for invalid member id %q", id)
		}
	}
}

func TestDecodeDataURLValidation(t *testing.T) {
	pngBytes := makePNGBytes(t, color.RGBA{R: 255, A: 255})
	jpgBytes := makeJPEGBytes(t)
	gifBytes := makeGIFBytes(t)
	webpBytes := makeMinimalWebPBytes()

	cases := []struct {
		name     string
		dataURL  string
		wantMIME string
		wantErr  bool
	}{
		{"valid png", "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes), "image/png", false},
		{"valid jpeg", "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpgBytes), "image/jpeg", false},
		{"valid jpg alias", "data:image/jpg;base64," + base64.StdEncoding.EncodeToString(jpgBytes), "image/jpeg", false},
		{"valid gif", "data:image/gif;base64," + base64.StdEncoding.EncodeToString(gifBytes), "image/gif", false},
		{"valid webp", "data:image/webp;base64," + base64.StdEncoding.EncodeToString(webpBytes), "image/webp", false},
		{"svg rejected", "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte("<svg></svg>")), "", true},
		{"spoofed png with html", "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("<html><script>alert(1)</script></html>")), "", true},
		{"mismatched mime", "data:image/png;base64," + base64.StdEncoding.EncodeToString(jpgBytes), "", true},
		{"not base64", "data:image/png,rawbytes", "", true},
		{"invalid base64", "data:image/png;base64,!!!not-base64!!!", "", true},
		{"oversized", "data:image/png;base64," + base64.StdEncoding.EncodeToString(append(pngBytes, make([]byte, MaxAvatarBytes+1)...)), "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, mime, err := DecodeDataURL(tc.dataURL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got mime=%q len=%d", mime, len(data))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mime != tc.wantMIME {
				t.Fatalf("got mime=%q, want %q", mime, tc.wantMIME)
			}
			if len(data) == 0 {
				t.Fatalf("expected non-empty decoded bytes")
			}
		})
	}
}

func TestStoreSyncSaveUpdateAndDelete(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "avatars")
	st := NewStore(dir)

	pngBytes := makePNGBytes(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	metaPNG, _ := json.Marshal(map[string]any{
		"look": map[string]any{
			"kind":    "image",
			"color":   "teal",
			"dataUrl": "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
		},
	})

	saved, ok, err := st.SyncFromMetadata("mem_01TEST", metaPNG)
	if err != nil || !ok {
		t.Fatalf("SyncFromMetadata png failed: ok=%v err=%v", ok, err)
	}
	if saved.ContentType != "image/png" || saved.ETag != ComputeETag(pngBytes) {
		t.Fatalf("unexpected saved avatar: %+v", saved)
	}
	if !st.Has("mem_01TEST") {
		t.Fatalf("expected Has(mem_01TEST) == true")
	}
	if _, err := os.Stat(filepath.Join(dir, "mem_01TEST.png")); err != nil {
		t.Fatalf("expected png file on disk: %v", err)
	}

	// Update to JPEG should atomically replace and remove stale .png.
	jpgBytes := makeJPEGBytes(t)
	metaJPG, _ := json.Marshal(map[string]any{
		"look": map[string]any{
			"kind":    "image",
			"color":   "teal",
			"dataUrl": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpgBytes),
		},
	})
	saved2, ok, err := st.SyncFromMetadata("mem_01TEST", metaJPG)
	if err != nil || !ok {
		t.Fatalf("SyncFromMetadata jpg failed: ok=%v err=%v", ok, err)
	}
	if saved2.ContentType != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", saved2.ContentType)
	}
	if _, err := os.Stat(filepath.Join(dir, "mem_01TEST.png")); !os.IsNotExist(err) {
		t.Fatalf("expected stale .png to be removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mem_01TEST.jpg")); err != nil {
		t.Fatalf("expected .jpg file on disk: %v", err)
	}

	// Switching back to letter removes the disk file.
	metaLetter, _ := json.Marshal(map[string]any{
		"look": map[string]any{
			"kind":  "letter",
			"color": "ember",
		},
	})
	_, ok, err = st.SyncFromMetadata("mem_01TEST", metaLetter)
	if err != nil || ok {
		t.Fatalf("expected letter sync ok=false err=nil, got ok=%v err=%v", ok, err)
	}
	if st.Has("mem_01TEST") {
		t.Fatalf("expected Has(mem_01TEST) == false after switching to letter")
	}
}

func TestStoreEnsureFromSourceLazyExtractAndSafeLocalKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "avatars")
	st := NewStore(dir)

	pngBytes := makePNGBytes(t, color.RGBA{R: 50, G: 100, B: 150, A: 255})
	meta, _ := json.Marshal(map[string]any{
		"look": map[string]any{
			"kind":    "image",
			"dataUrl": "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
		},
	})

	// Lazy extraction writes file to disk.
	av, ok, err := st.EnsureFromSource("mem_LAZY1", meta, nil)
	if err != nil || !ok {
		t.Fatalf("EnsureFromSource failed: ok=%v err=%v", ok, err)
	}
	if av.ContentType != "image/png" || !bytes.Equal(av.Data, pngBytes) {
		t.Fatalf("unexpected avatar bytes or type: %q len=%d", av.ContentType, len(av.Data))
	}
	if !st.Has("mem_LAZY1") {
		t.Fatalf("expected lazy extraction to write file to disk")
	}

	// Path traversal in memberID is rejected.
	if _, _, err := st.EnsureFromSource("../evil", meta, nil); err == nil {
		t.Fatalf("expected error on traversal memberID")
	}

	// Path traversal in avatarURL local key is ignored (returns ok=false).
	badKey := "../secret.png"
	if _, ok, err := st.EnsureFromSource("mem_NOAV", nil, &badKey); err != nil || ok {
		t.Fatalf("expected bad local key ignored, got ok=%v err=%v", ok, err)
	}

	// Valid local key inside avatar dir works.
	goodKey := "mem_LAZY1.png"
	av2, ok, err := st.EnsureFromSource("mem_ALIAS", nil, &goodKey)
	if err != nil || !ok || av2.ETag != av.ETag {
		t.Fatalf("expected valid local key to resolve, got ok=%v err=%v", ok, err)
	}
}
