package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/identity/internal/domain"
)

// SessionRepository implementa app.SessionRepository.
type SessionRepository struct {
	tx *postgres.TxManager
}

// NewSessionRepository cria o repositório.
func NewSessionRepository(tx *postgres.TxManager) *SessionRepository {
	return &SessionRepository{tx: tx}
}

// Create grava uma nova sessão.
func (r *SessionRepository) Create(ctx context.Context, session *domain.Session) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO sessions (id, user_id, family_id, token_hash, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		session.ID, session.UserID, session.FamilyID, session.TokenHash, session.ExpiresAt, session.CreatedAt)
	if err != nil {
		return fmt.Errorf("inserindo sessão: %w", err)
	}
	return nil
}

// ByTokenHash busca a sessão pelo hash do refresh token.
func (r *SessionRepository) ByTokenHash(ctx context.Context, tokenHash string) (*domain.Session, error) {
	var session domain.Session
	err := r.tx.DB(ctx).QueryRow(ctx, `
		SELECT id, user_id, family_id, token_hash, expires_at, used_at, revoked_at, created_at
		FROM sessions WHERE token_hash = $1`, tokenHash).
		Scan(&session.ID, &session.UserID, &session.FamilyID, &session.TokenHash,
			&session.ExpiresAt, &session.UsedAt, &session.RevokedAt, &session.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrInvalidRefresh
	}
	if err != nil {
		return nil, fmt.Errorf("lendo sessão: %w", err)
	}
	return &session, nil
}

// MarkUsed marca o refresh token como já trocado por um novo.
func (r *SessionRepository) MarkUsed(ctx context.Context, sessionID string, at time.Time) error {
	_, err := r.tx.DB(ctx).Exec(ctx,
		`UPDATE sessions SET used_at = $2 WHERE id = $1 AND used_at IS NULL`, sessionID, at)
	return err
}

// RevokeFamily revoga todas as sessões nascidas do mesmo login.
func (r *SessionRepository) RevokeFamily(ctx context.Context, familyID string, at time.Time) error {
	_, err := r.tx.DB(ctx).Exec(ctx,
		`UPDATE sessions SET revoked_at = $2 WHERE family_id = $1 AND revoked_at IS NULL`, familyID, at)
	return err
}

// RevokeAllForUser revoga todas as sessões de um usuário.
func (r *SessionRepository) RevokeAllForUser(ctx context.Context, userID string, at time.Time) error {
	_, err := r.tx.DB(ctx).Exec(ctx,
		`UPDATE sessions SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`, userID, at)
	return err
}

// DeleteExpired apaga sessões vencidas antes de `before`.
func (r *SessionRepository) DeleteExpired(ctx context.Context, before time.Time) (int64, error) {
	tag, err := r.tx.DB(ctx).Exec(ctx, `DELETE FROM sessions WHERE expires_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("limpando sessões: %w", err)
	}
	return tag.RowsAffected(), nil
}
