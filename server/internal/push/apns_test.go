package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

func generateTestKeyAndEncrypt(t *testing.T, encKey []byte, companyID string) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})

	block, err := aes.NewCipher(encKey)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatal(err)
	}
	aad := []byte("gian-im:apns-p8:" + companyID)
	return priv, gcm.Seal(nonce, nonce, pemBytes, aad)
}

func verifyES256JWT(t *testing.T, jwtStr string, pub *ecdsa.PublicKey, wantTeam, wantKey string) {
	t.Helper()
	parts := strings.Split(jwtStr, ".")
	if len(parts) != 3 {
		t.Fatalf("malformed JWT: %q", jwtStr)
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var hdr map[string]string
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
		t.Fatal(err)
	}
	if hdr["alg"] != "ES256" || hdr["kid"] != wantKey {
		t.Fatalf("unexpected JWT header: %+v", hdr)
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["iss"] != wantTeam {
		t.Fatalf("unexpected JWT iss: %+v", claims)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("invalid JWT sig len=%d err=%v", len(sig), err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("ES256 signature verification failed")
	}
}

func TestAPNsHTTP2SenderJWTCacheAndPayload(t *testing.T) {
	encKeySum := sha256.Sum256([]byte("test-encryption-key"))
	encKey := encKeySum[:]
	privKey, encP8 := generateTestKeyAndEncrypt(t, encKey, "co_1")

	var (
		mu             sync.Mutex
		gotProtoMajor  int
		gotPath        string
		gotAuths       []string
		gotTopic       string
		gotPushType    string
		gotBody        []byte
		nextStatusCode = http.StatusOK
		nextRespBody   = ""
	)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotProtoMajor = r.ProtoMajor
		gotPath = r.URL.Path
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		gotTopic = r.Header.Get("apns-topic")
		gotPushType = r.Header.Get("apns-push-type")
		gotBody = body
		status := nextStatusCode
		respBody := nextRespBody
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	var nowMu sync.Mutex
	cur := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		cur = cur.Add(d)
		nowMu.Unlock()
	}

	httpClient := srv.Client()
	sender := NewSender(SenderOptions{
		HTTPClient:        httpClient,
		ProductionBaseURL: srv.URL,
		SandboxBaseURL:    srv.URL,
		EncryptionKey:     encKey,
		Now:               nowFn,
	})

	creds := APNsCredentials{
		CompanyID:   "co_1",
		TeamID:      "TEAM123456",
		KeyID:       "KEY9876543",
		Topic:       "com.gian.ios",
		Environment: EnvProduction,
		P8KeyEnc:    encP8,
	}

	tokenHex := strings.Repeat("ab", 32)
	payload := BuildMessagePayload(
		c.Conversation{ID: "conv_chan_1", CompanyID: "co_1", Kind: c.Channel, Name: "engineering"},
		c.Message{ID: "msg_1", ConversationID: "conv_chan_1", RootID: "root_1", Sender: c.Actor{Kind: c.Bot, ID: "bot_1"}, Body: "Build succeeded on main"},
		"Code Bot",
	)

	res := sender.Send(t.Context(), creds, tokenHex, EnvProduction, "com.gian.ios", payload)
	if !res.OK || res.StatusCode != 200 || res.InvalidToken {
		t.Fatalf("unexpected send result: %+v", res)
	}

	mu.Lock()
	if gotProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 (protoMajor=2), got %d", gotProtoMajor)
	}
	if gotPath != "/3/device/"+tokenHex || gotTopic != "com.gian.ios" || gotPushType != "alert" {
		t.Fatalf("unexpected APNs headers/path: path=%s topic=%s type=%s", gotPath, gotTopic, gotPushType)
	}
	firstJWT := strings.TrimPrefix(gotAuths[0], "bearer ")
	verifyES256JWT(t, firstJWT, &privKey.PublicKey, "TEAM123456", "KEY9876543")

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatal(err)
	}
	aps := decoded["aps"].(map[string]any)
	alert := aps["alert"].(map[string]any)
	gian := decoded["gian"].(map[string]any)
	if alert["title"] != "#engineering" || alert["subtitle"] != "Code Bot" || alert["body"] != "Build succeeded on main" {
		t.Fatalf("unexpected aps.alert: %+v", alert)
	}
	if aps["sound"] != "default" || aps["mutable-content"] != float64(1) || aps["thread-id"] != "root_1" {
		t.Fatalf("unexpected aps fields: %+v", aps)
	}
	if gian["conversation_id"] != "conv_chan_1" || gian["root_id"] != "root_1" || gian["message_id"] != "msg_1" || gian["sender_id"] != "bot_1" {
		t.Fatalf("unexpected gian deep-link payload: %+v", gian)
	}
	mu.Unlock()

	// Within 45m, JWT must be reused from cache.
	advance(44 * time.Minute)
	res2 := sender.Send(t.Context(), creds, tokenHex, EnvProduction, "com.gian.ios", payload)
	if !res2.OK {
		t.Fatalf("second send failed: %+v", res2)
	}
	mu.Lock()
	secondJWT := strings.TrimPrefix(gotAuths[1], "bearer ")
	mu.Unlock()
	if secondJWT != firstJWT {
		t.Fatal("expected cached JWT within 45m window")
	}

	// After 45m, JWT must rotate.
	advance(2 * time.Minute)
	res3 := sender.Send(t.Context(), creds, tokenHex, EnvProduction, "com.gian.ios", payload)
	if !res3.OK {
		t.Fatalf("third send failed: %+v", res3)
	}
	mu.Lock()
	thirdJWT := strings.TrimPrefix(gotAuths[2], "bearer ")
	mu.Unlock()
	if thirdJWT == firstJWT {
		t.Fatal("expected JWT rotation after 45m")
	}
	verifyES256JWT(t, thirdJWT, &privKey.PublicKey, "TEAM123456", "KEY9876543")

	// Apple 410 Unregistered and 400 BadDeviceToken must flag InvalidToken=true.
	for _, tc := range []struct {
		name   string
		status int
		body   string
		prune  bool
	}{
		{"410 Unregistered", http.StatusGone, `{"reason":"Unregistered"}`, true},
		{"400 BadDeviceToken", http.StatusBadRequest, `{"reason":"BadDeviceToken"}`, true},
		{"400 PayloadTooLarge", http.StatusBadRequest, `{"reason":"PayloadTooLarge"}`, false},
		{"500 InternalServerError", http.StatusInternalServerError, `{"reason":"InternalServerError"}`, false},
	} {
		mu.Lock()
		nextStatusCode = tc.status
		nextRespBody = tc.body
		mu.Unlock()
		r := sender.Send(t.Context(), creds, tokenHex, EnvProduction, "com.gian.ios", payload)
		if r.OK || r.InvalidToken != tc.prune {
			t.Fatalf("%s: got ok=%v invalidToken=%v want ok=false invalidToken=%v", tc.name, r.OK, r.InvalidToken, tc.prune)
		}
		if strings.Contains(r.Detail, tokenHex) {
			t.Fatalf("device token leaked into error detail: %s", r.Detail)
		}
	}
}

type fakeTokenStore struct {
	mu      sync.Mutex
	tokens  map[string][]model.DevicePushToken
	pruned  []string
}

func (f *fakeTokenStore) ListActivePushTokensByMember(_ context.Context, memberID string) ([]model.DevicePushToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.DevicePushToken(nil), f.tokens[memberID]...), nil
}

func (f *fakeTokenStore) DeleteDevicePushTokenByValue(_ context.Context, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruned = append(f.pruned, token)
	for mid, list := range f.tokens {
		kept := list[:0]
		for _, tok := range list {
			if tok.Token != token {
				kept = append(kept, tok)
			}
		}
		f.tokens[mid] = kept
	}
	return nil
}

type fakeConfigStore struct {
	mu       sync.Mutex
	creds    APNsCredentials
	sent     int
	failed   int
	records  []string
}

func (f *fakeConfigStore) LoadAPNsCredentials(_ context.Context, companyID string) (APNsCredentials, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creds.CompanyID != companyID {
		return APNsCredentials{}, false, nil
	}
	return f.creds, true, nil
}

func (f *fakeConfigStore) RecordAPNsDelivery(_ context.Context, _ string, _ *string, status, detail string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if status == "sent" {
		f.sent++
	} else {
		f.failed++
	}
	f.records = append(f.records, status+":"+detail)
	return nil
}

type fakeMemberReader struct {
	members map[string][]c.Member
	names   map[string]string
}

func (f *fakeMemberReader) ListConversationMembers(_ context.Context, convID string) ([]c.Member, error) {
	return f.members[convID], nil
}

func (f *fakeMemberReader) ResolveSenderName(_ context.Context, memberID string) string {
	if n, ok := f.names[memberID]; ok {
		return n
	}
	return memberID
}

func TestDispatcherAsyncDeliveryPruningAndStats(t *testing.T) {
	encKeySum := sha256.Sum256([]byte("dispatcher-test-key"))
	encKey := encKeySum[:]
	_, encP8 := generateTestKeyAndEncrypt(t, encKey, "co_1")

	goodToken := strings.Repeat("aa", 32)
	goneToken := strings.Repeat("bb", 32)
	badToken := strings.Repeat("cc", 32)

	var (
		mu       sync.Mutex
		received []APNsPayload
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p APNsPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+goodToken):
			mu.Lock()
			received = append(received, p)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/"+goneToken):
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"reason":"Unregistered"}`)
		case strings.HasSuffix(r.URL.Path, "/"+badToken):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"reason":"BadDeviceToken"}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tokStore := &fakeTokenStore{
		tokens: map[string][]model.DevicePushToken{
			"mem_owner": {
				{DeviceID: "dev_ios_1", MemberID: "mem_owner", Platform: "ios", Token: goodToken, Environment: EnvProduction, BundleID: "com.gian.ios"},
				{DeviceID: "dev_ios_2", MemberID: "mem_owner", Platform: "ios", Token: goneToken, Environment: EnvSandbox, BundleID: "com.gian.ios"},
				{DeviceID: "dev_ios_3", MemberID: "mem_owner", Platform: "ios", Token: badToken, Environment: EnvProduction, BundleID: "com.gian.ios"},
			},
		},
	}
	cfgStore := &fakeConfigStore{
		creds: APNsCredentials{
			CompanyID:   "co_1",
			TeamID:      "TEAM123456",
			KeyID:       "KEY9876543",
			Topic:       "com.gian.ios",
			Environment: EnvProduction,
			P8KeyEnc:    encP8,
		},
	}
	memberReader := &fakeMemberReader{
		members: map[string][]c.Member{
			"dm_1": {
				{Actor: c.Actor{Kind: c.Human, ID: "mem_owner"}, Role: c.Owner},
				{Actor: c.Actor{Kind: c.Bot, ID: "bot_pa"}, Role: c.Participant},
			},
		},
		names: map[string]string{"bot_pa": "PA Assistant"},
	}

	sender := NewSender(SenderOptions{
		HTTPClient:        srv.Client(),
		ProductionBaseURL: srv.URL,
		SandboxBaseURL:    srv.URL,
		EncryptionKey:     encKey,
	})
	dispatcher := NewDispatcher(DispatcherOptions{
		Sender:  sender,
		Tokens:  tokStore,
		Configs: cfgStore,
		Members: memberReader,
		Workers: 2,
	})

	dmConv := c.Conversation{ID: "dm_1", CompanyID: "co_1", Kind: c.DM}

	// Owner's own message must NOT trigger push.
	dispatcher.Enqueue(dmConv, c.Message{
		ID: "msg_owner", ConversationID: dmConv.ID,
		Sender: c.Actor{Kind: c.Human, ID: "mem_owner"}, Body: "Hey bot",
	})

	// Bot message triggers push to all 3 tokens (1 OK, 2 pruned).
	dispatcher.Enqueue(dmConv, c.Message{
		ID: "msg_bot", ConversationID: dmConv.ID,
		Sender: c.Actor{Kind: c.Bot, ID: "bot_pa"}, Body: "Task finished!",
	})

	dispatcher.Stop()

	mu.Lock()
	if len(received) != 1 {
		t.Fatalf("expected 1 successful push payload, got %d", len(received))
	}
	got := received[0]
	mu.Unlock()

	if got.APS.Alert.Title != "PA Assistant" || got.APS.Alert.Subtitle != "" || got.APS.Alert.Body != "Task finished!" {
		t.Fatalf("unexpected DM alert: %+v", got.APS.Alert)
	}
	if got.APS.ThreadID != "dm_1" || got.Gian.ConversationID != "dm_1" || got.Gian.RootID != "" || got.Gian.MessageID != "msg_bot" || got.Gian.SenderID != "bot_pa" {
		t.Fatalf("unexpected DM gian payload: %+v", got)
	}

	cfgStore.mu.Lock()
	if cfgStore.sent != 1 || cfgStore.failed != 2 {
		t.Fatalf("stats mismatch: sent=%d failed=%d want 1/2", cfgStore.sent, cfgStore.failed)
	}
	cfgStore.mu.Unlock()

	tokStore.mu.Lock()
	if len(tokStore.pruned) != 2 || len(tokStore.tokens["mem_owner"]) != 1 || tokStore.tokens["mem_owner"][0].Token != goodToken {
		t.Fatalf("invalid tokens not pruned cleanly: pruned=%d remaining=%+v", len(tokStore.pruned), tokStore.tokens["mem_owner"])
	}
	tokStore.mu.Unlock()
}
