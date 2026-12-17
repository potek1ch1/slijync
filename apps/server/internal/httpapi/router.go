package httpapi

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/potek1ch1/slijync/apps/server/internal/config"
	db "github.com/potek1ch1/slijync/apps/server/sqlc"
)

const LoginSessionUserID = "loginSession"

//go:embed templates/index.html
var topHTML []byte

func NewRouter(dbPool *pgxpool.Pool, queries *db.Queries, logger *slog.Logger, googleOIDC config.GoogleOIDC, cfg config.Config, bucketConfig config.BucketClient) http.Handler {
	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(middleware.RealIP)
	router.Use(middleware.Recoverer)
	router.Use(requestLogger(logger))

	router.Get("/login", handleLogin())

	router.Get("/api/health", healthHandler(queries))
	router.Get("/api/auth/google/start", handleRedirect(googleOIDC, cfg))
	router.Get("/api/auth/google/callback", handleCallback(dbPool, queries, googleOIDC, logger, cfg))
	router.Get("/api/decks/{deckID}", getDeckHandler(dbPool, queries, logger, cfg, bucketConfig))

	// need login
	router.Group(func(r chi.Router) {
		r.Use(verifySession(queries, logger))

		r.Get("/", topHandler())
		r.Get("/api/me", handleUserInfo(queries, logger))
		r.Get("/api/me/decks", listDecksHandler(dbPool, queries, logger, cfg, bucketConfig))
		r.Post("/api/decks", createDeckHandler(dbPool, queries, logger, cfg, bucketConfig))
		r.Post("/api/decks/{deckID}/sessions", createSessionkHandler(queries, logger))
	})
	return router
}

func healthHandler(queries *db.Queries) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		if _, err := queries.HealthCheck(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

func topHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(topHTML)
	}
}

func requestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedAt := time.Now()
			next.ServeHTTP(w, r)
			logger.Info("http request",
				"request_id", middleware.GetReqID(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"duration_ms", time.Since(startedAt).Milliseconds(),
			)
		})
	}
}

func verifySession(queries *db.Queries, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

			handleNosession := func() {
				if r.URL.Path == "/" {
					http.Redirect(w, r, "/login", http.StatusFound)
					return
				}
				http.Error(w, "authentication required", http.StatusUnauthorized)
			}

			ctx := r.Context()
			requestID := middleware.GetReqID(ctx)
			sessionCookie, err := r.Cookie(SessionCookie)
			if err != nil {
				logger.Info("failed to get session cookie",
					"request_id", requestID, "err", err,
				)
				handleNosession()
				return
			}
			tokenHash := hashLoginSessionToken(sessionCookie.Value)

			loginSession, err := queries.GetLoginSessionByTokenHash(ctx, tokenHash[:])
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					logger.Info("session is not exist",
						"request_id", requestID, "err", err,
					)
					handleNosession()
					return
				} else {
					logger.Error("failed to get session",
						"request_id", requestID, "err", err,
					)
					http.Error(w, "internal server error", http.StatusInternalServerError)
					return
				}
			}
			ctx = context.WithValue(ctx, LoginSessionUserID, loginSession.UserID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
