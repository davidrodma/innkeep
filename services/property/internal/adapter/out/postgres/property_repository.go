// Package postgres contém os adaptadores de saída do serviço de propriedades
// para o PostgreSQL (implementações das portas de repositório).
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/property/internal/domain"
)

// PropertyRepository implementa app.PropertyRepository.
type PropertyRepository struct {
	tx *postgres.TxManager
}

// NewPropertyRepository cria o repositório.
func NewPropertyRepository(tx *postgres.TxManager) *PropertyRepository {
	return &PropertyRepository{tx: tx}
}

const propertyColumns = `id, slug, name, legal_name, tax_id, cadastur, kind, description, email, phone,
	address_line, address_district, address_city, address_state, address_postal_code, address_country,
	timezone, currency, check_in_time, check_out_time, deposit_percent, hold_minutes,
	cancellation_policy, pix_key, published, created_at, updated_at`

func scanProperty(row pgx.Row) (*domain.Property, error) {
	var (
		p    domain.Property
		kind string
	)
	err := row.Scan(&p.ID, &p.Slug, &p.Name, &p.LegalName, &p.TaxID, &p.Cadastur, &kind, &p.Description, &p.Email, &p.Phone,
		&p.Address.Line, &p.Address.District, &p.Address.City, &p.Address.State, &p.Address.PostalCode, &p.Address.Country,
		&p.Timezone, &p.Currency, &p.CheckInTime, &p.CheckOutTime, &p.DepositPercent, &p.HoldMinutes,
		&p.CancellationPolicy, &p.PixKey, &p.Published, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPropertyNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo propriedade: %w", err)
	}
	p.Kind = domain.Kind(kind)
	return &p, nil
}

func propertyArgs(p *domain.Property) []any {
	return []any{p.ID, p.Slug, p.Name, p.LegalName, p.TaxID, p.Cadastur, string(p.Kind), p.Description, p.Email, p.Phone,
		p.Address.Line, p.Address.District, p.Address.City, p.Address.State, p.Address.PostalCode, p.Address.Country,
		p.Timezone, p.Currency, p.CheckInTime, p.CheckOutTime, p.DepositPercent, p.HoldMinutes,
		p.CancellationPolicy, p.PixKey, p.Published, p.CreatedAt, p.UpdatedAt}
}

// Create insere a propriedade. Slug repetido vira ErrSlugTaken.
func (r *PropertyRepository) Create(ctx context.Context, p *domain.Property) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO properties (`+propertyColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27)`,
		propertyArgs(p)...)
	return mapPropertyError(err, "inserindo propriedade")
}

// Update grava todos os campos editáveis.
func (r *PropertyRepository) Update(ctx context.Context, p *domain.Property) error {
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE properties SET slug=$2, name=$3, legal_name=$4, tax_id=$5, cadastur=$6, kind=$7, description=$8,
			email=$9, phone=$10, address_line=$11, address_district=$12, address_city=$13, address_state=$14,
			address_postal_code=$15, address_country=$16, timezone=$17, currency=$18, check_in_time=$19,
			check_out_time=$20, deposit_percent=$21, hold_minutes=$22, cancellation_policy=$23, pix_key=$24,
			published=$25, created_at=$26, updated_at=$27
		WHERE id=$1`, propertyArgs(p)...)
	if err != nil {
		return mapPropertyError(err, "atualizando propriedade")
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrPropertyNotFound
	}
	return nil
}

// ByID busca por ID.
func (r *PropertyRepository) ByID(ctx context.Context, id string) (*domain.Property, error) {
	return scanProperty(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+propertyColumns+` FROM properties WHERE id = $1`, id))
}

// BySlug busca pelo slug.
func (r *PropertyRepository) BySlug(ctx context.Context, slug string) (*domain.Property, error) {
	return scanProperty(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+propertyColumns+` FROM properties WHERE slug = $1`, slug))
}

// List devolve as propriedades em ordem alfabética.
func (r *PropertyRepository) List(ctx context.Context, onlyPublished bool) ([]*domain.Property, error) {
	rows, err := r.tx.DB(ctx).Query(ctx,
		`SELECT `+propertyColumns+` FROM properties WHERE ($1 = FALSE OR published) ORDER BY name`, onlyPublished)
	if err != nil {
		return nil, fmt.Errorf("listando propriedades: %w", err)
	}
	defer rows.Close()

	var properties []*domain.Property
	for rows.Next() {
		property, err := scanProperty(rows)
		if err != nil {
			return nil, err
		}
		properties = append(properties, property)
	}
	return properties, rows.Err()
}

func mapPropertyError(err error, action string) error {
	if err == nil {
		return nil
	}
	if postgres.IsUniqueViolation(err) {
		return domain.ErrSlugTaken
	}
	return fmt.Errorf("%s: %w", action, err)
}
