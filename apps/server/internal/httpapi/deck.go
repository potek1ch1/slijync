package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/potek1ch1/slijync/apps/server/internal/config"
	db "github.com/potek1ch1/slijync/apps/server/sqlc"
)

const pdfURLLifetime = 1 * time.Hour

const (
	Owner    = "owner"
	Operator = "operator"
	Viewer   = "viewer"
)

type createSlideParams struct {
	slideDeckParams         db.CreateSlideDeckParams
	pdfVersionParams        db.CreatePDFVersionParams
	slideDeckMemberParams   db.AddSlideDeckMemberParams
	currentPDFVersionParams db.SetCurrentPDFVersionParams
}

func createDeckHandler(dbPool *pgxpool.Pool, queries *db.Queries, logger *slog.Logger, cfg config.Config, bucketConfig config.BucketClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		requestID := middleware.GetReqID(ctx)

		userID, ok := ctx.Value(LoginSessionUserID).(pgtype.UUID)
		if !ok {
			logger.Error("failed to get user ID from context", "request_id", requestID)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		err := r.ParseMultipartForm(8 << 20)
		if err != nil {
			logger.Info("failed to parse form", "request_id", requestID, "err", err)
			http.Error(w, "invalid multipart form", http.StatusBadRequest)
			return
		}
		defer r.MultipartForm.RemoveAll()

		file, fileHeader, err := r.FormFile("file")
		if err != nil {
			logger.Info("failed to receive PDF file", "request_id", requestID, "err", err)
			http.Error(w, "PDF file is required", http.StatusBadRequest)
			return
		}
		defer file.Close()

		title := strings.TrimSpace(r.PostForm.Get("title"))
		if title == "" {
			logger.Info("failed to validate title", "request_id", requestID)
			http.Error(w, "title is required", http.StatusBadRequest)
			return
		}

		pdfInfo, err := api.ReadAndValidate(ctx, file, nil)
		if err != nil {
			logger.Info("failed to validate PDF", "request_id", requestID, "err", err)
			http.Error(w, "invalid pdf", http.StatusBadRequest)
			return
		}

		_, err = file.Seek(0, io.SeekStart)
		if err != nil {
			logger.Error("failed to seek file", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		deckID := uuid.NewV7()
		pdfVersionID := uuid.NewV7()
		objKey := generateObjKey(deckID.String(), pdfVersionID.String())

		h := sha256.New()
		if _, err := io.Copy(h, file); err != nil {
			logger.Error("failed to hash PDF", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		fileHash := h.Sum(nil)

		_, err = file.Seek(0, io.SeekStart)
		if err != nil {
			logger.Error("failed to seek file", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		// store file to obj storage
		if err := uploadFile(ctx, bucketConfig, cfg.S3Bucket, objKey, file); err != nil {
			logger.Error("failed to upload file", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		slideDeckParams := db.CreateSlideDeckParams{
			ID: pgtype.UUID{
				Bytes: deckID,
				Valid: true,
			},
			Title:           title,
			CreatedByUserID: userID,
		}
		pdfVersionParams := db.CreatePDFVersionParams{
			ID: pgtype.UUID{
				Bytes: pdfVersionID,
				Valid: true,
			},
			SlideDeckID: pgtype.UUID{
				Bytes: deckID,
				Valid: true,
			},
			VersionNumber:   1,
			StorageKey:      objKey,
			PageCount:       int32(pdfInfo.PageCount),
			FileSizeBytes:   fileHeader.Size,
			Sha256:          fileHash,
			CreatedByUserID: userID,
		}

		slideDeckMemberParams := db.AddSlideDeckMemberParams{
			SlideDeckID: pgtype.UUID{
				Bytes: deckID,
				Valid: true,
			},
			UserID:          userID,
			Role:            Owner,
			CreatedByUserID: userID,
		}

		currentPDFVersionParams := db.SetCurrentPDFVersionParams{
			ID: pgtype.UUID{
				Bytes: deckID,
				Valid: true,
			},
			CurrentPdfVersionID: pgtype.UUID{
				Bytes: pdfVersionID,
				Valid: true,
			},
		}

		createSlideParams := createSlideParams{
			slideDeckParams:         slideDeckParams,
			pdfVersionParams:        pdfVersionParams,
			slideDeckMemberParams:   slideDeckMemberParams,
			currentPDFVersionParams: currentPDFVersionParams,
		}

		if err = createSlide(ctx, dbPool, queries, createSlideParams); err != nil {
			logger.Error("failed to create slide", "request_id", requestID, "err", err)

			// cause error in transaction
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := deleteFile(cleanupCtx, bucketConfig, cfg.S3Bucket, objKey); err != nil {
				logger.Error("failed to delete uploaded PDF", "request_id", requestID, "storage_key", objKey, "err", err)
			}
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		return
	}
}

type decksResponse struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Role  string `json:"role"`
}

type deckDetailResponse struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	PageCount int32  `json:"page_count"`
	PDFURL    string `json:"pdf_url"`
}

func getDeckHandler(dbPool *pgxpool.Pool, queries *db.Queries, logger *slog.Logger, cfg config.Config, bucketConfig config.BucketClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		requestID := middleware.GetReqID(ctx)

		deckID, err := uuid.Parse(r.PathValue("deckID"))
		if err != nil {
			logger.Info("failed to parse deck id", "request_id", requestID, "err", err)
			http.Error(w, "invalid deck id", http.StatusBadRequest)
			return
		}

		slideDeckDetail, err := queries.GetSlideDeckDetailByID(ctx, pgtype.UUID{Bytes: deckID, Valid: true})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				logger.Info("deck not found", "request_id", requestID, "err", err)
				http.Error(w, "deck not found", http.StatusNotFound)
				return
			}

			logger.Error("failed to get slide deck", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		pdfURL, err := generateObjURL(ctx, bucketConfig, cfg.S3Bucket, slideDeckDetail.StorageKey)
		if err != nil {
			logger.Error("failed to generate presigned URL", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, deckDetailResponse{
			ID:        slideDeckDetail.ID.String(),
			Title:     slideDeckDetail.Title,
			PageCount: slideDeckDetail.PageCount,
			PDFURL:    pdfURL,
		})
	}
}

func listDecksHandler(dbPool *pgxpool.Pool, queries *db.Queries, logger *slog.Logger, cfg config.Config, bucketConfig config.BucketClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		requestID := middleware.GetReqID(ctx)

		userID, ok := ctx.Value(LoginSessionUserID).(pgtype.UUID)
		if !ok {
			logger.Error("failed to get user ID from context", "request_id", requestID)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		listSlideDecks, err := queries.ListSlideDecksForUser(ctx, userID)
		if err != nil {
			logger.Error("failed to get slide decks", "request_id", requestID, "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		response := make([]decksResponse, 0, len(listSlideDecks))
		for _, deck := range listSlideDecks {
			response = append(response, decksResponse{ID: deck.ID.String(), Title: deck.Title, Role: deck.Role})
		}

		writeJSON(w, http.StatusOK, response)
	}
}

func createSlide(ctx context.Context, dbPool *pgxpool.Pool, queries *db.Queries, createSlideParams createSlideParams) error {
	tx, err := dbPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}

	defer tx.Rollback(ctx)
	txQueries := queries.WithTx(tx)

	_, err = txQueries.CreateSlideDeck(ctx, createSlideParams.slideDeckParams)
	if err != nil {
		return fmt.Errorf("failed to create slide deck: %w", err)
	}

	_, err = txQueries.AddSlideDeckMember(ctx, createSlideParams.slideDeckMemberParams)
	if err != nil {
		return fmt.Errorf("failed to add member to slide deck: %w", err)
	}

	_, err = txQueries.CreatePDFVersion(ctx, createSlideParams.pdfVersionParams)
	if err != nil {
		return fmt.Errorf("failed to create pdf version: %w", err)
	}

	_, err = txQueries.SetCurrentPDFVersion(ctx, createSlideParams.currentPDFVersionParams)
	if err != nil {
		return fmt.Errorf("failed to set pdf version: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

func deleteFile(ctx context.Context, bucketConfig config.BucketClient, bucket string, objKey string) error {
	_, err := bucketConfig.S3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objKey),
	})
	if err != nil {
		return fmt.Errorf("failed to delete file: %w", err)
	}
	return nil
}

func uploadFile(ctx context.Context, bucketConfig config.BucketClient, bucket string, objKey string, file multipart.File) error {
	_, err := bucketConfig.S3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objKey),
		Body:   file,
	})
	if err != nil {
		return fmt.Errorf("failed to upload file: %w", err)
	}
	return nil
}

func generateObjKey(deckID string, pdfVersionID string) string {
	return "decks/" + deckID + "/versions/" + pdfVersionID + ".pdf"
}

func generateObjURL(ctx context.Context, bucketConfig config.BucketClient, bucket string, objKey string) (string, error) {
	request, err := bucketConfig.PresignClient.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(objKey),
	}, func(opts *s3.PresignOptions) {
		opts.Expires = pdfURLLifetime
	})
	if err != nil {
		return "", fmt.Errorf("failed to generate presigned URL: %w", err)
	}
	return request.URL, nil
}
