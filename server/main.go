package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	"github.com/telpirion/MyHerodotus/ai"
	db "github.com/telpirion/MyHerodotus/databases"
	"github.com/telpirion/MyHerodotus/generated"
	"golang.org/x/time/rate"
)

const (
	maxRequestBodyBytes = 16 << 10 // 16 KiB
	maxMessageRunes     = 2000
	maxHistoryTurns     = 10
	greetingMessage     = "Hello! I hear that you want to go on a trip somewhere. Tell me about it—or try Ancient Guides mode to explore Herodotus and Pausanias."
)

type predictor interface {
	Predict(ctx context.Context, query, modality string, history []*generated.ConversationBit) (string, string, error)
	CountTokens(ctx context.Context, text string) (int32, error)
}

type conversationStore interface {
	SaveConversation(ctx context.Context, collectionName, userKey string, convo *generated.ConversationBit) (string, error)
	UpdateConversation(ctx context.Context, collectionName, userKey, documentID, rating string) error
	GetRecentConversations(ctx context.Context, collectionName, userKey string, limit int) ([]*generated.ConversationBit, error)
}

type firestoreRetriever struct {
	store      *db.Store
	collection string
}

func (r firestoreRetriever) SearchPassages(ctx context.Context, query []float32, limit int) ([]db.RetrievedPassage, error) {
	return r.store.SearchPassages(ctx, r.collection, query, limit)
}

type firebaseWebConfig struct {
	APIKey            string `json:"apiKey"`
	AuthDomain        string `json:"authDomain"`
	ProjectID         string `json:"projectId"`
	StorageBucket     string `json:"storageBucket,omitempty"`
	MessagingSenderID string `json:"messagingSenderId,omitempty"`
	AppID             string `json:"appId,omitempty"`
}

type appConfig struct {
	ProjectID           string
	CollectionName      string
	EmbeddingCollection string
	FirestoreDB         string
	HasTunedGemini      bool
	EnableDLP           bool
	SiteDir             string
	FaviconPath         string
	Firebase            firebaseWebConfig
}

type serverApp struct {
	cfg      appConfig
	ai       predictor
	store    conversationStore
	redactor PIIRedactor
	verifier TokenVerifier
	limiter  *apiRateLimiter
}

type userMessage struct {
	Message string `json:"message" binding:"required"`
	Model   string `json:"model" binding:"required"`
}

type userRating struct {
	UserRating string `json:"rating" binding:"required"`
	DocumentID string `json:"document" binding:"required"`
}

type clientErrorReport struct {
	Code string `json:"code" binding:"required"`
}

func main() {
	// Load .env only when present for local development; Cloud Run injects env vars directly.
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("unable to load .env file; continuing with process environment", "err", err)
	}

	projectID := firstNonEmpty(os.Getenv("PROJECT_ID"), os.Getenv("GOOGLE_CLOUD_PROJECT"))
	if projectID == "" {
		logger.Error("PROJECT_ID environment variable is required")
		os.Exit(1)
	}

	ctx := context.Background()
	aiCfg := ai.ConfigFromEnv(projectID)
	cfg := appConfig{
		ProjectID:           projectID,
		CollectionName:      db.CollectionNameFromEnv(),
		EmbeddingCollection: db.EmbeddingCollectionFromEnv(),
		FirestoreDB:         db.DBNameFromEnv(),
		HasTunedGemini:      aiCfg.HasTunedGemini(),
		EnableDLP:           !strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_DLP")), "false"),
		SiteDir:             resolveSiteDir(),
		FaviconPath:         resolveFaviconPath(),
		Firebase: firebaseWebConfig{
			APIKey:            strings.TrimSpace(os.Getenv("FIREBASE_API_KEY")),
			AuthDomain:        firstNonEmpty(os.Getenv("FIREBASE_AUTH_DOMAIN"), projectID+".firebaseapp.com"),
			ProjectID:         firstNonEmpty(os.Getenv("FIREBASE_PROJECT_ID"), projectID),
			StorageBucket:     strings.TrimSpace(os.Getenv("FIREBASE_STORAGE_BUCKET")),
			MessagingSenderID: strings.TrimSpace(os.Getenv("FIREBASE_MESSAGING_SENDER_ID")),
			AppID:             strings.TrimSpace(os.Getenv("FIREBASE_APP_ID")),
		},
	}

	store, err := db.NewStore(ctx, projectID, cfg.FirestoreDB)
	if err != nil {
		logger.Error("failed to initialize Firestore client", "database", cfg.FirestoreDB, "err", err)
		os.Exit(1)
	}
	defer store.Close()

	retriever := firestoreRetriever{store: store, collection: cfg.EmbeddingCollection}
	aiSvc, err := ai.NewService(ctx, aiCfg, retriever)
	if err != nil {
		logger.Error("failed to initialize Vertex AI client", "err", err)
		os.Exit(1)
	}

	verifier, err := newFirebaseVerifier(ctx, cfg.Firebase.ProjectID)
	if err != nil {
		logger.Error("failed to initialize Firebase Auth verifier", "err", err)
		os.Exit(1)
	}

	var redactor PIIRedactor
	if cfg.EnableDLP {
		r, err := newDLPRedactor(ctx, projectID)
		if err != nil {
			logger.Error("failed to initialize DLP client; conversation persistence will be skipped until fixed", "err", err)
		} else {
			defer r.Close()
			redactor = r
		}
	}

	app := &serverApp{
		cfg:      cfg,
		ai:       aiSvc,
		store:    store,
		redactor: redactor,
		verifier: verifier,
		limiter: newAPIRateLimiter(
			rate.Every(time.Minute/perUserRatePerMin),
			perUserBurst,
			rate.Every(time.Minute/globalRatePerMin),
			globalBurst,
		),
	}

	router := app.buildRouter()

	addr := strings.TrimSpace(os.Getenv("ADDR"))
	if addr == "" {
		port := firstNonEmpty(os.Getenv("PORT"), "8080")
		addr = ":" + port
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	logger.Info("starting MyHerodotus",
		"addr", addr,
		"project", projectID,
		"firestore_db", cfg.FirestoreDB,
		"embedding_collection", cfg.EmbeddingCollection,
		"gemini_model", aiCfg.GeminiModel,
		"vertex_location", aiCfg.Location,
		"embedding_model", aiCfg.EmbeddingModel,
		"has_tuned_gemini", cfg.HasTunedGemini,
		"dlp_enabled", cfg.EnableDLP,
	)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func resolveSiteDir() string {
	for _, candidate := range []string{"./site", "../site"} {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
	}
	return "./site"
}

func resolveFaviconPath() string {
	for _, candidate := range []string{"./favicon.ico", "./server/favicon.ico"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return "./favicon.ico"
}

func (a *serverApp) buildRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(securityHeadersMiddleware(a.cfg.Firebase.AuthDomain))

	r.LoadHTMLGlob(filepath.Join(a.cfg.SiteDir, "html", "*.html"))
	r.Static("/js", filepath.Join(a.cfg.SiteDir, "js"))
	r.Static("/css", filepath.Join(a.cfg.SiteDir, "css"))
	r.StaticFile("/favicon.ico", a.cfg.FaviconPath)

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.GET("/config.js", a.configJSHandler)
	r.GET("/", a.loginHandler)
	r.GET("/home", a.homePageHandler)
	r.GET("/error", a.errorPageHandler)

	// TODO(security): Authentication uses stateless Firebase ID tokens sent via Authorization: Bearer
	// headers rather than session cookies, so CSRF tokens do not apply to these endpoints.
	api := r.Group("/")
	api.Use(requireAuth(a.verifier))
	api.Use(rateLimitMiddleware(a.limiter))
	api.Use(maxBodyBytes(maxRequestBodyBytes))
	{
		api.POST("/home", a.respondToUserHandler)
		api.POST("/rateResponse", a.rateResponseHandler)
		api.POST("/predict", a.predictHandler)
		api.POST("/logClientError", a.clientErrorHandler)
	}

	return r
}

func (a *serverApp) configJSHandler(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if a.cfg.Firebase.APIKey == "" {
		c.String(http.StatusServiceUnavailable, "// Firebase client configuration is not set.\n")
		return
	}
	payload, err := json.Marshal(a.cfg.Firebase)
	if err != nil {
		logger.Error("failed to marshal Firebase web config", "err", err)
		c.String(http.StatusInternalServerError, "// Configuration error.\n")
		return
	}
	body := fmt.Sprintf("export const firebaseConfig = %s;\n", payload)
	c.Data(http.StatusOK, "application/javascript; charset=utf-8", []byte(body))
}

func (a *serverApp) loginHandler(c *gin.Context) {
	c.HTML(http.StatusOK, "login.html", gin.H{})
}

func (a *serverApp) homePageHandler(c *gin.Context) {
	// Serve only the static shell with no user data; index.js verifies Firebase auth
	// and sends the verified Bearer ID token on every API call.
	c.HTML(http.StatusOK, "index.html", gin.H{
		"Message":        greetingMessage,
		"HasTunedGemini": a.cfg.HasTunedGemini,
	})
}

func (a *serverApp) errorPageHandler(c *gin.Context) {
	c.HTML(http.StatusOK, "error.html", gin.H{})
}

func validateUserMessage(msg *userMessage) error {
	msg.Message = strings.TrimSpace(msg.Message)
	msg.Model = strings.TrimSpace(msg.Model)
	if msg.Message == "" {
		return errors.New("message cannot be empty")
	}
	if utf8.RuneCountInString(msg.Message) > maxMessageRunes {
		return fmt.Errorf("message exceeds %d characters", maxMessageRunes)
	}
	if msg.Model == "" {
		return errors.New("model is required")
	}
	return nil
}

func writePredictionError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ai.ErrGemmaUnavailable), errors.Is(err, ai.ErrTunedUnavailable), errors.Is(err, ai.ErrInvalidModel):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		logger.Error("prediction failed", "err", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Oops! I had trouble answering that. Please try again in a moment."})
	}
}

func (a *serverApp) respondToUserHandler(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign-in required"})
		return
	}

	var msg userMessage
	if err := c.ShouldBindJSON(&msg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if err := validateUserMessage(&msg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	reqCtx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	userKey := hashUserID(user.UID)
	var history []*generated.ConversationBit
	if a.store != nil {
		var err error
		history, err = a.store.GetRecentConversations(reqCtx, a.cfg.CollectionName, userKey, maxHistoryTurns)
		if err != nil {
			logger.Warn("failed loading conversation history; continuing without history", "err", err)
		}
	}

	botResponse, promptName, err := a.ai.Predict(reqCtx, msg.Message, msg.Model, history)
	if err != nil {
		writePredictionError(c, err)
		return
	}

	docID := a.persistConversation(reqCtx, userKey, msg.Message, msg.Model, promptName, botResponse)

	c.JSON(http.StatusOK, gin.H{
		"Message": struct {
			Message    string `json:"Message"`
			DocumentID string `json:"DocumentID"`
		}{
			Message:    botResponse,
			DocumentID: docID,
		},
	})
}

func (a *serverApp) persistConversation(ctx context.Context, userKey, rawUserMsg, modelName, promptName, rawBotResp string) string {
	if a.store == nil {
		return ""
	}
	cleanUser := rawUserMsg
	cleanBot := rawBotResp
	if a.cfg.EnableDLP {
		if a.redactor == nil {
			logger.Warn("skipping conversation persistence because DLP is enabled but uninitialized")
			return ""
		}
		var err error
		cleanUser, err = a.redactor.Deidentify(ctx, rawUserMsg)
		if err != nil {
			logger.Warn("DLP failed on user message; skipping persistence", "err", err)
			return ""
		}
		cleanBot, err = a.redactor.Deidentify(ctx, rawBotResp)
		if err != nil {
			logger.Warn("DLP failed on bot response; skipping persistence", "err", err)
			return ""
		}
	}

	userTokens, _ := a.ai.CountTokens(ctx, cleanUser)
	botTokens, _ := a.ai.CountTokens(ctx, cleanBot)

	convo := &generated.ConversationBit{
		UserQuery:   cleanUser,
		BotResponse: cleanBot,
		Created:     time.Now().Unix(),
		Model:       strings.ToLower(modelName),
		Prompt:      promptName,
		TokenCount:  userTokens + botTokens,
	}
	docID, err := a.store.SaveConversation(ctx, a.cfg.CollectionName, userKey, convo)
	if err != nil {
		logger.Warn("failed saving conversation", "err", err)
		return ""
	}
	return docID
}

func (a *serverApp) rateResponseHandler(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign-in required"})
		return
	}

	var rating userRating
	if err := c.ShouldBindJSON(&rating); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid rating payload"})
		return
	}
	if rating.UserRating != "thumbUp" && rating.UserRating != "thumbDown" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rating must be thumbUp or thumbDown"})
		return
	}
	if !db.IsSafeDocID(rating.DocumentID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid document ID"})
		return
	}
	if a.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unavailable"})
		return
	}

	reqCtx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	userKey := hashUserID(user.UID)
	if err := a.store.UpdateConversation(reqCtx, a.cfg.CollectionName, userKey, rating.DocumentID, rating.UserRating); err != nil {
		logger.Warn("failed recording rating", "err", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "couldn't record rating"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": "rating logged"})
}

func (a *serverApp) predictHandler(c *gin.Context) {
	var msg userMessage
	if err := c.ShouldBindJSON(&msg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if err := validateUserMessage(&msg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	reqCtx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	botResponse, _, err := a.ai.Predict(reqCtx, msg.Message, msg.Model, nil)
	if err != nil {
		writePredictionError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"Message": struct {
			Message string `json:"Message"`
		}{
			Message: botResponse,
		},
	})
}

func (a *serverApp) clientErrorHandler(c *gin.Context) {
	var report clientErrorReport
	if err := c.ShouldBindJSON(&report); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid error payload"})
		return
	}
	code := strings.TrimSpace(report.Code)
	if len(code) > 64 {
		code = code[:64]
	}
	logger.Warn("client error reported", "code", code)
	c.JSON(http.StatusOK, gin.H{"status": "logged"})
}
