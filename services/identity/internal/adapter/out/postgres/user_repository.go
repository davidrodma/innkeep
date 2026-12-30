// Package postgres contém os adaptadores de saída do identity para o
// PostgreSQL: implementações das portas de repositório definidas em app.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel/access"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/identity/internal/domain"
)

// UserRepository implementa app.UserRepository.
type UserRepository struct {
	tx *postgres.TxManager
}

// NewUserRepository cria o repositório.
func NewUserRepository(tx *postgres.TxManager) *UserRepository { return &UserRepository{tx: tx} }

// As listas de IDs são gravadas como UUID[]. O "::text[]" na leitura e na
// escrita deixa o pgx trafegar o valor como []string do Go.
const userColumns = `id, email, name, password_hash, role, property_ids::text[], active, last_login_at, created_at, updated_at`

func scanUser(row pgx.Row) (*domain.User, error) {
	var (
		user domain.User
		role string
	)
	err := row.Scan(&user.ID, &user.Email, &user.Name, &user.PasswordHash, &role,
		&user.PropertyIDs, &user.Active, &user.LastLoginAt, &user.CreatedAt, &user.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo usuário: %w", err)
	}
	user.Role = access.Role(role)
	return &user, nil
}

// Create insere um usuário. E-mail repetido vira ErrEmailTaken.
func (r *UserRepository) Create(ctx context.Context, user *domain.User) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO users (id, email, name, password_hash, role, property_ids, active, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6::text[]::uuid[], $7, $8, $9)`,
		user.ID, user.Email, user.Name, user.PasswordHash, string(user.Role),
		nonNil(user.PropertyIDs), user.Active, user.CreatedAt, user.UpdatedAt)
	if postgres.IsUniqueViolation(err) {
		return domain.ErrEmailTaken
	}
	if err != nil {
		return fmt.Errorf("inserindo usuário: %w", err)
	}
	return nil
}

// Update grava os dados cadastrais.
func (r *UserRepository) Update(ctx context.Context, user *domain.User) error {
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE users SET name = $2, role = $3, property_ids = $4::text[]::uuid[], active = $5, updated_at = $6
		WHERE id = $1`,
		user.ID, user.Name, string(user.Role), nonNil(user.PropertyIDs), user.Active, user.UpdatedAt)
	if err != nil {
		return fmt.Errorf("atualizando usuário: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}
	return nil
}

// UpdatePassword troca o hash da senha.
func (r *UserRepository) UpdatePassword(ctx context.Context, userID, passwordHash string) error {
	tag, err := r.tx.DB(ctx).Exec(ctx,
		`UPDATE users SET password_hash = $2, updated_at = now() WHERE id = $1`, userID, passwordHash)
	if err != nil {
		return fmt.Errorf("atualizando senha: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}
	return nil
}

// ByID busca por ID.
func (r *UserRepository) ByID(ctx context.Context, id string) (*domain.User, error) {
	return scanUser(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, id))
}

// ByEmail busca por e-mail (já normalizado em minúsculas).
func (r *UserRepository) ByEmail(ctx context.Context, email string) (*domain.User, error) {
	return scanUser(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE email = $1`, email))
}

// List devolve todos os usuários em ordem alfabética.
func (r *UserRepository) List(ctx context.Context) ([]*domain.User, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `SELECT `+userColumns+` FROM users ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("listando usuários: %w", err)
	}
	defer rows.Close()

	var users []*domain.User
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

// Count devolve o total de usuários.
func (r *UserRepository) Count(ctx context.Context) (int, error) {
	var count int
	err := r.tx.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&count)
	return count, err
}

// CountActiveAdmins devolve quantos administradores ativos existem.
func (r *UserRepository) CountActiveAdmins(ctx context.Context) (int, error) {
	var count int
	err := r.tx.DB(ctx).QueryRow(ctx,
		`SELECT count(*) FROM users WHERE role = $1 AND active`, string(access.RoleAdmin)).Scan(&count)
	return count, err
}

// TouchLogin registra o último login.
func (r *UserRepository) TouchLogin(ctx context.Context, userID string, at time.Time) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `UPDATE users SET last_login_at = $2 WHERE id = $1`, userID, at)
	return err
}

// nonNil garante um array vazio (e não NULL) no banco.
func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
