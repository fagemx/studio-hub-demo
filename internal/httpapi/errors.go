package httpapi

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/studio-hub/studio-hub/internal/security"
)

// respondInternalError keeps database/driver details in server logs only.
func respondInternalError(c *gin.Context, deps Dependencies, code string, err error) {
	rid := security.GetRequestID(c)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict", "message": "The resource already exists.", "request_id": rid})
		return
	}
	if deps.Logger != nil {
		deps.Logger.ErrorContext(c.Request.Context(), "request_failed", "request_id", rid, "error_code", code, "error", err)
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": code, "message": "The request could not be completed.", "request_id": rid})
}
