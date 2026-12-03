package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/potek1ch1/slijync/apps/server/sqlc"
)

type userResponse struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

func handleUserInfo(queries *db.Queries, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		requestID := middleware.GetReqID(ctx)
		userID, ok := ctx.Value(LoginSessionUserID).(pgtype.UUID)
		if !ok {
			logger.Error("failed to get user ID from context", "request_id", requestID)
			http.Error(w, "authenticate failed", http.StatusInternalServerError)
			return
		}

		user, err := queries.GetUserByID(ctx, userID)
		if err != nil {
			logger.Error("failed to get user", "request_id", requestID, "err", err)
			http.Error(w, "authenticate failed", http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, userResponse{
			ID:          user.ID.String(),
			Email:       user.Email,
			DisplayName: user.DisplayName,
		})
	}
}
