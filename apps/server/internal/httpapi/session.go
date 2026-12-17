package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"uuid"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/potek1ch1/slijync/apps/server/sqlc"
)

func createSessionkHandler(queries *db.Queries, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		requestID := middleware.GetReqID(ctx)

		deckID, err := uuid.Parse(r.PathValue("deckID"))
		if err != nil {
			logger.Info("failed to parse deck ID", "request_id", requestID, "err", err)
			http.Error(w, "invalid deck id", http.StatusBadRequest)
			return
		}

		userID, ok := ctx.Value(LoginSessionUserID).(pgtype.UUID)
		if !ok {
			logger.Error("failed to get user ID from context", "request_id", requestID)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		getSlideDeckMemberParams := db.GetSlideDeckMemberParams{SlideDeckID: pgtype.UUID{Bytes: deckID, Valid: true}, UserID: userID}

		_, err = queries.GetSlideDeckByID(ctx, getSlideDeckMemberParams.SlideDeckID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				logger.Info("slide deck not found", "request_id", requestID, "deck_id", deckID.String())
				http.Error(w, "slide deck not found", http.StatusNotFound)
				return
			}
			logger.Error("failed to get slide deck", "request_id", requestID, "deck_id", deckID.String(), "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		slideDeckMember, err := queries.GetSlideDeckMember(ctx, getSlideDeckMemberParams)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				logger.Info("permission denied to create session", "request_id", requestID, "deck_id", deckID.String(), "user_id", userID.String(), "reason", "not a deck member")
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			logger.Error("failed to get slide deck member", "request_id", requestID, "deck_id", deckID.String(), "user_id", userID.String(), "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		if slideDeckMember.Role != "owner" && slideDeckMember.Role != "operator" {
			logger.Info("permission denied to create session", "request_id", requestID, "deck_id", deckID.String(), "user_id", userID.String(), "role", slideDeckMember.Role, "reason", "insufficient role")
			http.Error(w, "invalid request", http.StatusForbidden)
			return
		}

		createSessionParams := db.CreateSessionParams{
			ID: pgtype.UUID{
				Bytes: uuid.NewV7(),
				Valid: true,
			},
			SlideDeckID:     slideDeckMember.SlideDeckID,
			CreatedByUserID: userID,
		}

		session, err := queries.CreateSession(ctx, createSessionParams)
		if err != nil {
			logger.Error("failed to create session", "request_id", requestID, "deck_id", deckID.String(), "user_id", userID.String(), "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusCreated, struct {
			ID string `json:"id"`
		}{
			ID: session.ID.String(),
		})
	}
}
