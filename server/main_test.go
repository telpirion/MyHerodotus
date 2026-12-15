package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/telpirion/MyHerodotus/ai"
	"github.com/telpirion/MyHerodotus/generated"
	"golang.org/x/time/rate"
)

type fakeVerifier struct {
	users map[string]VerifiedUser
}

func (f fakeVerifier) VerifyIDToken(_ context.Context, tok string) (VerifiedUser, error) {
	u, ok := f.users[tok]
	if !ok {
		return VerifiedUser{}, errors.New("invalid token")
	}
	return u, nil
}

type fakePredictor struct {
	mu          sync.Mutex
	lastModel   string
	lastQuery   string
	lastHistory int
	hasTuned    bool
}

func (f *fakePredictor) Predict(_ context.Context, query, modality string, history []*generated.ConversationBit) (string, string, error) {
	mod, err := ai.ParseModality(modality, f.hasTuned)
	if err != nil {
		return "", "", err
	}
	f.mu.Lock()
	f.lastModel = string(mod)
	f.lastQuery = query
	f.lastHistory = len(history)
	f.mu.Unlock()
	return "Reply for: " + query, "test-prompt", nil
}

func (f *fakePredictor) CountTokens(_ context.Context, _ string) (int32, error) {
	return 10, nil
}

type fakeStore struct {
	mu      sync.Mutex
	saved   map[string][]*generated.ConversationBit
	ratings map[string]string
}

func (f *fakeStore) SaveConversation(_ context.Context, _, userKey string, convo *generated.ConversationBit) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saved == nil {
		f.saved = map[string][]*generated.ConversationBit{}
	}
	f.saved[userKey] = append(f.saved[userKey], convo)
	return "doc-1", nil
}

func (f *fakeStore) UpdateConversation(_ context.Context, _, userKey, documentID, rating string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ratings == nil {
		f.ratings = map[string]string{}
	}
	f.ratings[userKey+"/"+documentID] = rating
	return nil
}

func (f *fakeStore) GetRecentConversations(_ context.Context, _, userKey string, _ int) ([]*generated.ConversationBit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*generated.ConversationBit(nil), f.saved[userKey]...), nil
}

type fakeRedactor struct {
	fail bool
}

func (f fakeRedactor) Deidentify(_ context.Context, s string) (string, error) {
	if f.fail {
		return "", errors.New("dlp unavailable")
	}
	return strings.ReplaceAll(s, "secret@example.com", "[EMAIL_ADDRESS]"), nil
}

func newTestApp(hasTuned bool, failDLP bool) (*serverApp, *fakePredictor, *fakeStore) {
	gin.SetMode(gin.TestMode)
	pred := &fakePredictor{hasTuned: hasTuned}
	store := &fakeStore{}
	app := &serverApp{
		cfg: appConfig{
			ProjectID:      "telpirion-com",
			CollectionName: "Herodotus",
			HasTunedGemini: hasTuned,
			EnableDLP:      true,
			SiteDir:        "../site",
			FaviconPath:    "./favicon.ico",
			Firebase: firebaseWebConfig{
				APIKey:     "test-api-key",
				AuthDomain: "telpirion-com.firebaseapp.com",
				ProjectID:  "telpirion-com",
			},
		},
		ai:       pred,
		store:    store,
		redactor: fakeRedactor{fail: failDLP},
		verifier: fakeVerifier{users: map[string]VerifiedUser{
			"tok-alice": {UID: "alice"},
			"tok-bob":   {UID: "bob"},
		}},
		limiter: newAPIRateLimiter(rate.Limit(100), 100, rate.Limit(200), 200),
	}
	return app, pred, store
}

func TestPublicPagesAndSecurityHeaders(t *testing.T) {
	app, _, _ := newTestApp(false, false)
	r := app.buildRouter()

	recLogin := httptest.NewRecorder()
	r.ServeHTTP(recLogin, httptest.NewRequest(http.MethodGet, "/", nil))
	if recLogin.Code != http.StatusOK || !strings.Contains(recLogin.Body.String(), "Sign my guestbook!") {
		t.Fatalf("login page unexpected: status=%d", recLogin.Code)
	}
	if got := recLogin.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if got := recLogin.Header().Get("Cross-Origin-Opener-Policy"); got != "same-origin-allow-popups" {
		t.Errorf("COOP = %q", got)
	}

	recHome := httptest.NewRecorder()
	r.ServeHTTP(recHome, httptest.NewRequest(http.MethodGet, "/home", nil))
	homeHTML := recHome.Body.String()
	if recHome.Code != http.StatusOK {
		t.Fatalf("home status = %d", recHome.Code)
	}
	if strings.Contains(homeHTML, `value="gemma"`) {
		t.Errorf("Gemma option should be removed from dropdown")
	}
	if strings.Contains(homeHTML, `value="gemini-tuned"`) {
		t.Errorf("Gemini-Tuned option should be hidden when unconfigured")
	}
	if !strings.Contains(homeHTML, "Tuned Gemma and tuned Gemini models are available upon request.") {
		t.Errorf("missing upon-request note")
	}

	recCfg := httptest.NewRecorder()
	r.ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "/config.js", nil))
	if recCfg.Code != http.StatusOK || !strings.Contains(recCfg.Body.String(), `"projectId":"telpirion-com"`) {
		t.Fatalf("/config.js unexpected: status=%d body=%q", recCfg.Code, recCfg.Body.String())
	}
}

func TestAuthAndUserIsolationAndGemmaRejection(t *testing.T) {
	app, pred, store := newTestApp(false, false)
	r := app.buildRouter()

	// Unauthenticated API calls must return 401.
	for _, path := range []string{"/home", "/predict", "/rateResponse", "/logClientError"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{"message":"hi","model":"gemini"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s without auth = %d, want 401", path, rec.Code)
		}
	}

	// Alice sends a message containing an email; DLP redacts before saving.
	postJSON := func(path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	rec := postJSON("/home", "tok-alice", `{"message":"My email is secret@example.com, tell me about Delphi","model":"embeddings-assisted"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("Alice POST /home = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Message struct {
			Message    string `json:"Message"`
			DocumentID string `json:"DocumentID"`
		} `json:"Message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Message.DocumentID != "doc-1" {
		t.Errorf("DocumentID = %q, want doc-1", resp.Message.DocumentID)
	}
	aliceSaved := store.saved[hashUserID("alice")]
	if len(aliceSaved) != 1 || strings.Contains(aliceSaved[0].UserQuery, "secret@example.com") {
		t.Errorf("expected redacted Alice message, got %+v", aliceSaved)
	}

	// Bob must not see Alice's conversation history.
	recBob := postJSON("/home", "tok-bob", `{"message":"Where should I go?","model":"gemini"}`)
	if recBob.Code != http.StatusOK {
		t.Fatalf("Bob POST /home = %d", recBob.Code)
	}
	if pred.lastHistory != 0 {
		t.Errorf("Bob saw %d history turns (expected 0)", pred.lastHistory)
	}

	// Gemma and unconfigured Gemini-Tuned return 400.
	if recGemma := postJSON("/predict", "tok-alice", `{"message":"hi","model":"gemma"}`); recGemma.Code != http.StatusBadRequest {
		t.Errorf("gemma status = %d, want 400", recGemma.Code)
	}
	if recTuned := postJSON("/predict", "tok-alice", `{"message":"hi","model":"gemini-tuned"}`); recTuned.Code != http.StatusBadRequest {
		t.Errorf("gemini-tuned status = %d, want 400", recTuned.Code)
	}

	// Invalid rating value and path-like doc ID are rejected.
	if recBad := postJSON("/rateResponse", "tok-alice", `{"rating":"evil","document":"doc-1"}`); recBad.Code != http.StatusBadRequest {
		t.Errorf("bad rating status = %d, want 400", recBad.Code)
	}
	if recBadID := postJSON("/rateResponse", "tok-alice", `{"rating":"thumbUp","document":"../bob"}`); recBadID.Code != http.StatusBadRequest {
		t.Errorf("bad doc id status = %d, want 400", recBadID.Code)
	}
	if recOK := postJSON("/rateResponse", "tok-alice", `{"rating":"thumbUp","document":"doc-1"}`); recOK.Code != http.StatusOK {
		t.Errorf("valid rating status = %d, want 200", recOK.Code)
	}
}

func TestDLPFailureSkipsPersistence(t *testing.T) {
	app, _, store := newTestApp(false, true)
	r := app.buildRouter()

	req := httptest.NewRequest(http.MethodPost, "/home", bytes.NewBufferString(`{"message":"secret@example.com","model":"gemini"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok-alice")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(store.saved[hashUserID("alice")]) != 0 {
		t.Errorf("expected unredacted message NOT to be saved when DLP fails")
	}
}

func TestRateLimiterEnforced(t *testing.T) {
	app, _, _ := newTestApp(false, false)
	app.limiter = newAPIRateLimiter(rate.Limit(0.01), 2, rate.Limit(100), 100)
	r := app.buildRouter()

	for i := range 3 {
		req := httptest.NewRequest(http.MethodPost, "/predict", bytes.NewBufferString(`{"message":"hi","model":"gemini"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok-alice")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if i < 2 && rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i, rec.Code)
		}
		if i == 2 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("request %d = %d, want 429", i, rec.Code)
		}
	}
}
