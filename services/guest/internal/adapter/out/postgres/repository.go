// Package postgres contém os adaptadores de saída do serviço de hóspedes
// para o PostgreSQL.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/fieldcrypt"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/guest/internal/domain"
)

// GuestRepository implementa app.GuestRepository.
//
// É aqui que o número do documento é cifrado na ida e decifrado na volta: o
// domínio e a aplicação trabalham com o valor em texto puro e não sabem que a
// criptografia existe — ela é um detalhe de persistência, isolado no adaptador.
type GuestRepository struct {
	tx     *postgres.TxManager
	cipher *fieldcrypt.Cipher
}

// NewGuestRepository cria o repositório.
func NewGuestRepository(tx *postgres.TxManager, cipher *fieldcrypt.Cipher) *GuestRepository {
	return &GuestRepository{tx: tx, cipher: cipher}
}

const guestColumns = `id, full_name, email, phone, birth_date, gender, nationality, profession,
	document_type, document_enc, document_issuer, address_line, address_district, address_city, address_state,
	address_postal_code, address_country, notes, marketing_consent, created_at, updated_at, anonymized_at`

func (r *GuestRepository) scan(row pgx.Row) (*domain.Guest, error) {
	var (
		g            domain.Guest
		birthDate    *time.Time
		documentType string
		documentEnc  []byte
	)
	err := row.Scan(&g.ID, &g.FullName, &g.Email, &g.Phone, &birthDate, &g.Gender, &g.Nationality, &g.Profession,
		&documentType, &documentEnc, &g.DocumentIssuer, &g.Address.Line, &g.Address.District, &g.Address.City,
		&g.Address.State, &g.Address.PostalCode, &g.Address.Country, &g.Notes, &g.MarketingConsent,
		&g.CreatedAt, &g.UpdatedAt, &g.AnonymizedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrGuestNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo hóspede: %w", err)
	}
	if birthDate != nil {
		g.BirthDate = kernel.DateOf(*birthDate)
	}
	g.DocumentType = domain.DocumentType(documentType)
	if g.DocumentNumber, err = r.cipher.Decrypt(documentEnc); err != nil {
		return nil, fmt.Errorf("decifrando documento do hóspede %s: %w", g.ID, err)
	}
	return &g, nil
}

// documentIndex é o índice cego usado para buscar pelo documento exato.
func (r *GuestRepository) documentIndex(documentType domain.DocumentType, number string) *string {
	if number == "" {
		return nil
	}
	index := r.cipher.BlindIndex(string(documentType) + ":" + number)
	return &index
}

func (r *GuestRepository) args(g *domain.Guest) ([]any, error) {
	documentEnc, err := r.cipher.Encrypt(g.DocumentNumber)
	if err != nil {
		return nil, err
	}
	var birthDate *time.Time
	if !g.BirthDate.IsZero() {
		t := g.BirthDate.Time()
		birthDate = &t
	}
	return []any{g.ID, g.FullName, g.Email, g.Phone, birthDate, g.Gender, g.Nationality, g.Profession,
		string(g.DocumentType), documentEnc, g.DocumentIssuer, g.Address.Line, g.Address.District, g.Address.City,
		g.Address.State, g.Address.PostalCode, g.Address.Country, g.Notes, g.MarketingConsent,
		g.CreatedAt, g.UpdatedAt, g.AnonymizedAt, r.documentIndex(g.DocumentType, g.DocumentNumber)}, nil
}

// Create insere o hóspede.
func (r *GuestRepository) Create(ctx context.Context, g *domain.Guest) error {
	args, err := r.args(g)
	if err != nil {
		return err
	}
	_, err = r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO guests (`+guestColumns+`, document_index)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)`, args...)
	if err != nil {
		return fmt.Errorf("inserindo hóspede: %w", err)
	}
	return nil
}

// Update grava todos os campos do hóspede.
func (r *GuestRepository) Update(ctx context.Context, g *domain.Guest) error {
	args, err := r.args(g)
	if err != nil {
		return err
	}
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE guests SET full_name=$2, email=$3, phone=$4, birth_date=$5, gender=$6, nationality=$7, profession=$8,
			document_type=$9, document_enc=$10, document_issuer=$11, address_line=$12, address_district=$13,
			address_city=$14, address_state=$15, address_postal_code=$16, address_country=$17, notes=$18,
			marketing_consent=$19, created_at=$20, updated_at=$21, anonymized_at=$22, document_index=$23
		WHERE id=$1`, args...)
	if err != nil {
		return fmt.Errorf("atualizando hóspede: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrGuestNotFound
	}
	return nil
}

// ByID busca por ID.
func (r *GuestRepository) ByID(ctx context.Context, id string) (*domain.Guest, error) {
	return r.scan(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+guestColumns+` FROM guests WHERE id = $1`, id))
}

// ByDocument busca pelo documento exato, comparando índices cegos.
func (r *GuestRepository) ByDocument(ctx context.Context, documentType domain.DocumentType, number string) (*domain.Guest, error) {
	index := r.documentIndex(documentType, number)
	if index == nil {
		return nil, domain.ErrGuestNotFound
	}
	return r.scan(r.tx.DB(ctx).QueryRow(ctx,
		`SELECT `+guestColumns+` FROM guests WHERE document_index = $1 ORDER BY updated_at DESC LIMIT 1`, *index))
}

// Search busca por nome, e-mail ou telefone.
func (r *GuestRepository) Search(ctx context.Context, query string, limit, offset int) ([]*domain.Guest, int, error) {
	pattern := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.TrimSpace(query)) + "%"
	const where = `anonymized_at IS NULL AND (full_name ILIKE $1 OR email ILIKE $1 OR phone ILIKE $1)`

	var total int
	if err := r.tx.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM guests WHERE `+where, pattern).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("contando hóspedes: %w", err)
	}
	rows, err := r.tx.DB(ctx).Query(ctx,
		`SELECT `+guestColumns+` FROM guests WHERE `+where+` ORDER BY full_name LIMIT $2 OFFSET $3`, pattern, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("buscando hóspedes: %w", err)
	}
	defer rows.Close()

	var guests []*domain.Guest
	for rows.Next() {
		guest, err := r.scan(rows)
		if err != nil {
			return nil, 0, err
		}
		guests = append(guests, guest)
	}
	return guests, total, rows.Err()
}

// ---- Fichas de registro (FNRH) ----

// RegistrationRepository implementa app.RegistrationRepository.
type RegistrationRepository struct {
	tx *postgres.TxManager
}

// NewRegistrationRepository cria o repositório.
func NewRegistrationRepository(tx *postgres.TxManager) *RegistrationRepository {
	return &RegistrationRepository{tx: tx}
}

const cardColumns = `id, reservation_id, property_id, guest_id, is_primary, purpose_of_trip, transport,
	origin_city, origin_state, origin_country, destination_city, destination_state, destination_country,
	vehicle_plate, check_in, check_out, checked_in_at, checked_out_at, consent_at, created_by, created_at`

// ReplaceForReservation substitui as fichas de uma reserva.
func (r *RegistrationRepository) ReplaceForReservation(ctx context.Context, reservationID string, cards []*domain.RegistrationCard) error {
	db := r.tx.DB(ctx)
	if _, err := db.Exec(ctx, `DELETE FROM registration_cards WHERE reservation_id = $1`, reservationID); err != nil {
		return fmt.Errorf("removendo fichas anteriores: %w", err)
	}
	for _, c := range cards {
		_, err := db.Exec(ctx, `
			INSERT INTO registration_cards (`+cardColumns+`)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
			c.ID, c.ReservationID, c.PropertyID, c.GuestID, c.Primary, c.PurposeOfTrip, c.Transport,
			c.Origin.City, c.Origin.State, c.Origin.Country,
			c.Destination.City, c.Destination.State, c.Destination.Country,
			c.VehiclePlate, c.CheckIn.Time(), c.CheckOut.Time(), c.CheckedInAt, c.CheckedOutAt,
			c.ConsentAt, c.CreatedBy, c.CreatedAt)
		if err != nil {
			return fmt.Errorf("inserindo ficha: %w", err)
		}
	}
	return nil
}

// ByReservation lista as fichas de uma reserva (titular primeiro).
func (r *RegistrationRepository) ByReservation(ctx context.Context, reservationID string) ([]*domain.RegistrationCard, error) {
	return r.list(ctx, `WHERE reservation_id = $1 ORDER BY is_primary DESC, created_at, id`, reservationID)
}

// ByGuest lista as fichas (estadias) de um hóspede, da mais recente à mais antiga.
func (r *RegistrationRepository) ByGuest(ctx context.Context, guestID string) ([]*domain.RegistrationCard, error) {
	return r.list(ctx, `WHERE guest_id = $1 ORDER BY check_in DESC`, guestID)
}

func (r *RegistrationRepository) list(ctx context.Context, where string, arg any) ([]*domain.RegistrationCard, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `SELECT `+cardColumns+` FROM registration_cards `+where, arg)
	if err != nil {
		return nil, fmt.Errorf("listando fichas: %w", err)
	}
	defer rows.Close()

	var cards []*domain.RegistrationCard
	for rows.Next() {
		var (
			c                 domain.RegistrationCard
			checkIn, checkOut time.Time
		)
		if err := rows.Scan(&c.ID, &c.ReservationID, &c.PropertyID, &c.GuestID, &c.Primary, &c.PurposeOfTrip, &c.Transport,
			&c.Origin.City, &c.Origin.State, &c.Origin.Country,
			&c.Destination.City, &c.Destination.State, &c.Destination.Country,
			&c.VehiclePlate, &checkIn, &checkOut, &c.CheckedInAt, &c.CheckedOutAt,
			&c.ConsentAt, &c.CreatedBy, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("lendo ficha: %w", err)
		}
		c.CheckIn, c.CheckOut = kernel.DateOf(checkIn), kernel.DateOf(checkOut)
		cards = append(cards, &c)
	}
	return cards, rows.Err()
}

// StampCheckIn grava o instante real da entrada nas fichas da reserva.
func (r *RegistrationRepository) StampCheckIn(ctx context.Context, reservationID string, at time.Time) error {
	_, err := r.tx.DB(ctx).Exec(ctx,
		`UPDATE registration_cards SET checked_in_at = $2 WHERE reservation_id = $1`, reservationID, at)
	return err
}

// StampCheckOut grava o instante real da saída nas fichas da reserva.
func (r *RegistrationRepository) StampCheckOut(ctx context.Context, reservationID string, at time.Time) error {
	_, err := r.tx.DB(ctx).Exec(ctx,
		`UPDATE registration_cards SET checked_out_at = $2 WHERE reservation_id = $1`, reservationID, at)
	return err
}
