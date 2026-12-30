package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/reservation/internal/app/port"
	"github.com/davidrodma/innkeep/services/reservation/internal/domain"
)

// ViewRepository implementa port.ViewRepository: o modelo de leitura.
type ViewRepository struct {
	tx *postgres.TxManager
}

// NewViewRepository cria o repositório.
func NewViewRepository(tx *postgres.TxManager) *ViewRepository { return &ViewRepository{tx: tx} }

const viewColumns = `id, code, property_id, room_type_id, room_id::text, room_name, check_in, check_out,
	adults, children, holder_name, holder_email, holder_phone, source, external_ref, group_code, notes, status,
	nightly_rates, total_cents, deposit_due_cents, currency, hold_expires_at, payment_collect, overbooked,
	registration_completed, primary_guest_id::text, pending_change, cancel_reason, reject_reason, reject_detail,
	requested_at, confirmed_at, checked_in_at, checked_out_at, closed_at, version`

func scanView(row pgx.Row) (*port.ReservationView, error) {
	var (
		v                 port.ReservationView
		roomID, guestID   *string
		checkIn, checkOut time.Time
		rates, pending    []byte
	)
	err := row.Scan(&v.ID, &v.Code, &v.PropertyID, &v.RoomTypeID, &roomID, &v.RoomName, &checkIn, &checkOut,
		&v.Adults, &v.Children, &v.Holder.Name, &v.Holder.Email, &v.Holder.Phone, &v.Source, &v.ExternalRef,
		&v.GroupCode, &v.Notes, &v.Status, &rates, &v.TotalCents, &v.DepositDueCents, &v.Currency,
		&v.HoldExpiresAt, &v.PaymentCollect, &v.Overbooked, &v.RegistrationCompleted, &guestID, &pending,
		&v.CancelReason, &v.RejectReason, &v.RejectDetail,
		&v.RequestedAt, &v.ConfirmedAt, &v.CheckedInAt, &v.CheckedOutAt, &v.ClosedAt, &v.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo reserva: %w", err)
	}
	if roomID != nil {
		v.RoomID = *roomID
	}
	if guestID != nil {
		v.PrimaryGuestID = *guestID
	}
	v.CheckIn, v.CheckOut = kernel.DateOf(checkIn), kernel.DateOf(checkOut)
	v.Nights = v.CheckIn.DaysUntil(v.CheckOut)
	if err := json.Unmarshal(rates, &v.NightlyRates); err != nil {
		return nil, fmt.Errorf("lendo diárias da reserva %s: %w", v.ID, err)
	}
	if len(pending) > 0 && string(pending) != "null" {
		if err := json.Unmarshal(pending, &v.PendingChange); err != nil {
			return nil, fmt.Errorf("lendo alteração pendente da reserva %s: %w", v.ID, err)
		}
	}
	return &v, nil
}

// Upsert grava a projeção da reserva. Como recebe o estado completo, aplicar
// a mesma projeção duas vezes é inofensivo (idempotente).
func (r *ViewRepository) Upsert(ctx context.Context, v port.ReservationView) error {
	rates, err := json.Marshal(v.NightlyRates)
	if err != nil {
		return err
	}
	var pending []byte
	if v.PendingChange != nil {
		if pending, err = json.Marshal(v.PendingChange); err != nil {
			return err
		}
	}
	_, err = r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO reservation_views (`+strings.ReplaceAll(strings.ReplaceAll(viewColumns, "::text", ""), "\n", " ")+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37)
		ON CONFLICT (id) DO UPDATE SET
			room_type_id = EXCLUDED.room_type_id, room_id = EXCLUDED.room_id, room_name = EXCLUDED.room_name,
			check_in = EXCLUDED.check_in, check_out = EXCLUDED.check_out,
			adults = EXCLUDED.adults, children = EXCLUDED.children,
			holder_name = EXCLUDED.holder_name, holder_email = EXCLUDED.holder_email, holder_phone = EXCLUDED.holder_phone,
			notes = EXCLUDED.notes, status = EXCLUDED.status, nightly_rates = EXCLUDED.nightly_rates,
			total_cents = EXCLUDED.total_cents, deposit_due_cents = EXCLUDED.deposit_due_cents,
			hold_expires_at = EXCLUDED.hold_expires_at, overbooked = EXCLUDED.overbooked,
			registration_completed = EXCLUDED.registration_completed, primary_guest_id = EXCLUDED.primary_guest_id,
			pending_change = EXCLUDED.pending_change, cancel_reason = EXCLUDED.cancel_reason,
			reject_reason = EXCLUDED.reject_reason, reject_detail = EXCLUDED.reject_detail,
			confirmed_at = EXCLUDED.confirmed_at, checked_in_at = EXCLUDED.checked_in_at,
			checked_out_at = EXCLUDED.checked_out_at, closed_at = EXCLUDED.closed_at,
			version = EXCLUDED.version, updated_at = now()`,
		v.ID, v.Code, v.PropertyID, v.RoomTypeID, nullable(v.RoomID), v.RoomName, v.CheckIn.Time(), v.CheckOut.Time(),
		v.Adults, v.Children, v.Holder.Name, v.Holder.Email, v.Holder.Phone, v.Source, v.ExternalRef,
		v.GroupCode, v.Notes, v.Status, rates, v.TotalCents, v.DepositDueCents, v.Currency,
		v.HoldExpiresAt, v.PaymentCollect, v.Overbooked, v.RegistrationCompleted, nullable(v.PrimaryGuestID), pending,
		v.CancelReason, v.RejectReason, v.RejectDetail,
		v.RequestedAt, v.ConfirmedAt, v.CheckedInAt, v.CheckedOutAt, v.ClosedAt, v.Version)
	if postgres.IsUniqueViolation(err) {
		return kernel.Conflict("reservation.code_collision", "conflito ao gerar o localizador; tente novamente")
	}
	if err != nil {
		return fmt.Errorf("gravando projeção da reserva: %w", err)
	}
	return nil
}

// ByID busca por ID.
func (r *ViewRepository) ByID(ctx context.Context, id string) (*port.ReservationView, error) {
	return scanView(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+viewColumns+` FROM reservation_views WHERE id = $1`, id))
}

// ByCode busca pelo localizador.
func (r *ViewRepository) ByCode(ctx context.Context, code string) (*port.ReservationView, error) {
	return scanView(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+viewColumns+` FROM reservation_views WHERE code = $1`, code))
}

// List aplica os filtros e devolve a página pedida e o total.
//
// O WHERE é montado dinamicamente, mas TODO valor vai como parâmetro ($1,
// $2...) — nunca concatenado no texto do SQL. É isso que impede SQL injection.
func (r *ViewRepository) List(ctx context.Context, f port.ListFilter) ([]port.ReservationView, int, error) {
	var (
		conditions []string
		args       []any
	)
	add := func(condition string, value any) {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf(condition, len(args)))
	}
	add("property_id = $%d", f.PropertyID)
	if len(f.Statuses) > 0 {
		add("status = ANY($%d)", f.Statuses)
	}
	if !f.From.IsZero() {
		add("check_out > $%d", f.From.Time())
	}
	if !f.To.IsZero() {
		add("check_in < $%d", f.To.Time())
	}
	if !f.CheckInOn.IsZero() {
		add("check_in = $%d", f.CheckInOn.Time())
	}
	if !f.CheckOutOn.IsZero() {
		add("check_out = $%d", f.CheckOutOn.Time())
	}
	if query := strings.TrimSpace(f.Query); query != "" {
		args = append(args, "%"+escapeLike(query)+"%")
		n := len(args)
		conditions = append(conditions,
			fmt.Sprintf("(holder_name ILIKE $%d OR code ILIKE $%d OR external_ref ILIKE $%d)", n, n, n))
	}
	where := strings.Join(conditions, " AND ")

	var total int
	if err := r.tx.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM reservation_views WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("contando reservas: %w", err)
	}

	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	args = append(args, limit, f.Offset)
	rows, err := r.tx.DB(ctx).Query(ctx, fmt.Sprintf(
		`SELECT `+viewColumns+` FROM reservation_views WHERE `+where+
			` ORDER BY check_in, requested_at LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listando reservas: %w", err)
	}
	defer rows.Close()

	var views []port.ReservationView
	for rows.Next() {
		view, err := scanView(rows)
		if err != nil {
			return nil, 0, err
		}
		views = append(views, *view)
	}
	return views, total, rows.Err()
}

// ExpiredHolds lista reservas pendentes com o prazo do sinal vencido.
func (r *ViewRepository) ExpiredHolds(ctx context.Context, now time.Time, limit int) ([]string, error) {
	return r.ids(ctx, `SELECT id::text FROM reservation_views
		WHERE status = 'PENDING' AND hold_expires_at IS NOT NULL AND hold_expires_at <= $1
		ORDER BY hold_expires_at LIMIT $2`, now, limit)
}

// StaleRequests lista reservas que aguardam o inventário há tempo demais.
func (r *ViewRepository) StaleRequests(ctx context.Context, before time.Time, limit int) ([]string, error) {
	return r.ids(ctx, `SELECT id::text FROM reservation_views
		WHERE status = 'REQUESTED' AND requested_at <= $1 ORDER BY requested_at LIMIT $2`, before, limit)
}

// Truncate esvazia o modelo de leitura (usado antes de reconstruí-lo).
func (r *ViewRepository) Truncate(ctx context.Context) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `TRUNCATE reservation_views`)
	return err
}

func (r *ViewRepository) ids(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// escapeLike neutraliza os curingas do LIKE no texto digitado pelo usuário.
func escapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

func nullable(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// ---- Políticas das propriedades (cópia local) ----

// PolicyRepository implementa port.PolicyRepository.
type PolicyRepository struct {
	tx *postgres.TxManager
}

// NewPolicyRepository cria o repositório.
func NewPolicyRepository(tx *postgres.TxManager) *PolicyRepository { return &PolicyRepository{tx: tx} }

// Upsert grava as políticas recebidas por evento.
func (r *PolicyRepository) Upsert(ctx context.Context, p port.PropertyPolicy) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO property_policies (property_id, name, timezone, currency, deposit_percent, hold_minutes, published)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (property_id) DO UPDATE SET name = EXCLUDED.name, timezone = EXCLUDED.timezone,
			currency = EXCLUDED.currency, deposit_percent = EXCLUDED.deposit_percent,
			hold_minutes = EXCLUDED.hold_minutes, published = EXCLUDED.published`,
		p.PropertyID, p.Name, p.Timezone, p.Currency, p.DepositPercent, p.HoldMinutes, p.Published)
	if err != nil {
		return fmt.Errorf("gravando políticas da propriedade: %w", err)
	}
	return nil
}

// ByProperty busca as políticas de uma propriedade.
func (r *PolicyRepository) ByProperty(ctx context.Context, propertyID string) (*port.PropertyPolicy, error) {
	var p port.PropertyPolicy
	err := r.tx.DB(ctx).QueryRow(ctx, `
		SELECT property_id, name, timezone, currency, deposit_percent, hold_minutes, published
		FROM property_policies WHERE property_id = $1`, propertyID).
		Scan(&p.PropertyID, &p.Name, &p.Timezone, &p.Currency, &p.DepositPercent, &p.HoldMinutes, &p.Published)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, kernel.NotFound("property.not_found", "propriedade não encontrada")
	}
	if err != nil {
		return nil, fmt.Errorf("lendo políticas da propriedade: %w", err)
	}
	return &p, nil
}
