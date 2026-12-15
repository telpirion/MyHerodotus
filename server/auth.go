package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	firebase "firebase.google.com/go/v4"
	fbauth "firebase.google.com/go/v4/auth"
	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
)

const (
	ctxUserKey = "verifiedUser"

	perUserRatePerMin = 10
	perUserBurst      = 5
	globalRatePerMin  = 30
	globalBurst       = 10
	maxTrackedClients = 2048
	clientIdleTTL     = 30 * time.Minute
)

// VerifiedUser holds the authenticated caller's Firebase identity.
type VerifiedUser struct {
	UID string
}

// TokenVerifier validates a Firebase ID token and returns the verified caller.
type TokenVerifier interface {
	VerifyIDToken(ctx context.Context, idToken string) (VerifiedUser, error)
}

type firebaseVerifier struct {
	client *fbauth.Client
}

func newFirebaseVerifier(ctx context.Context, projectID string) (*firebaseVerifier, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("auth: projectID is required")
	}
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: projectID})
	if err != nil {
		return nil, err
	}
	client, err := app.Auth(ctx)
	if err != nil {
		return nil, err
	}
	return &firebaseVerifier{client: client}, nil
}

func (f *firebaseVerifier) VerifyIDToken(ctx context.Context, idToken string) (VerifiedUser, error) {
	tok, err := f.client.VerifyIDToken(ctx, idToken)
	if err != nil {
		return VerifiedUser{}, err
	}
	if strings.TrimSpace(tok.UID) == "" {
		return VerifiedUser{}, errors.New("auth: token missing uid")
	}
	return VerifiedUser{UID: tok.UID}, nil
}

func extractBearerToken(header string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func requireAuth(verifier TokenVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if verifier == nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "authentication unavailable"})
			return
		}
		token := extractBearerToken(c.GetHeader("Authorization"))
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "sign-in required"})
			return
		}
		reqCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		user, err := verifier.VerifyIDToken(reqCtx, token)
		if err != nil {
			logger.Warn("auth token rejected", "path", c.FullPath(), "err", err)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired session; please sign in again"})
			return
		}
		c.Set(ctxUserKey, user)
		c.Next()
	}
}

func currentUser(c *gin.Context) (VerifiedUser, bool) {
	v, ok := c.Get(ctxUserKey)
	if !ok {
		return VerifiedUser{}, false
	}
	u, ok := v.(VerifiedUser)
	return u, ok
}

type clientLimiter struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// apiRateLimiter enforces both a per-user and an instance-wide token-bucket limit.
type apiRateLimiter struct {
	mu      sync.Mutex
	global  *rate.Limiter
	clients map[string]*clientLimiter
	perKey  rate.Limit
	burst   int
}

func newAPIRateLimiter(perKey rate.Limit, burst int, global rate.Limit, globalBurst int) *apiRateLimiter {
	return &apiRateLimiter{
		global:  rate.NewLimiter(global, globalBurst),
		clients: make(map[string]*clientLimiter),
		perKey:  perKey,
		burst:   burst,
	}
}

func (rl *apiRateLimiter) Allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if !rl.global.Allow() {
		return false
	}
	now := time.Now()
	if len(rl.clients) >= maxTrackedClients {
		for k, entry := range rl.clients {
			if now.Sub(entry.lastSeen) > clientIdleTTL {
				delete(rl.clients, k)
			}
		}
		if len(rl.clients) >= maxTrackedClients {
			return false
		}
	}
	entry, ok := rl.clients[key]
	if !ok {
		entry = &clientLimiter{limiter: rate.NewLimiter(rl.perKey, rl.burst)}
		rl.clients[key] = entry
	}
	entry.lastSeen = now
	return entry.limiter.Allow()
}

func rateLimitMiddleware(rl *apiRateLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := "ip:" + c.ClientIP()
		if user, ok := currentUser(c); ok && user.UID != "" {
			key = "uid:" + user.UID
		}
		if !rl.Allow(key) {
			c.Header("Retry-After", "10")
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests; please wait a moment and try again"})
			return
		}
		c.Next()
	}
}

func maxBodyBytes(limit int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		c.Next()
	}
}

func isSafeCSPOriginHost(host string) bool {
	if host == "" || len(host) > 255 {
		return false
	}
	for i := 0; i < len(host); i++ {
		ch := host[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '-' || ch == ':'
		if !ok {
			return false
		}
	}
	return true
}

func securityHeadersMiddleware(authDomain string) gin.HandlerFunc {
	frameSrc := "https://accounts.google.com"
	if isSafeCSPOriginHost(authDomain) {
		frameSrc = fmt.Sprintf("https://%s https://accounts.google.com", authDomain)
	}
	// TODO(security): Third-party CDN scripts/styles (gstatic Firebase, jsDelivr, cdnjs, Google Fonts)
	// are pinned to exact versions where supported; migrate to self-hosted bundles or SRI where possible.
	csp := strings.Join([]string{
		"default-src 'self'",
		"script-src 'self' https://www.gstatic.com https://apis.google.com https://cdn.jsdelivr.net https://cdnjs.cloudflare.com",
		"style-src 'self' https://cdn.jsdelivr.net https://fonts.googleapis.com",
		"font-src 'self' https://fonts.gstatic.com",
		"img-src 'self' data: https:",
		"connect-src 'self' https://identitytoolkit.googleapis.com https://securetoken.googleapis.com https://www.googleapis.com",
		"frame-src " + frameSrc,
		"frame-ancestors 'none'",
		"object-src 'none'",
		"base-uri 'self'",
	}, "; ")

	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		c.Header("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
		c.Header("Content-Security-Policy", csp)
		c.Next()
	}
}
