// Package postgres contém os adaptadores de saída do serviço financeiro para
// o PostgreSQL.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/billing/internal/app"
	"github.com/davidrodma/innkeep/services/billing/internal/domain"
)

// FolioRepository implementa app.FolioRepository.
type FolioRepository struct {
	tx *postgres.TxManager
}

// NewFolioRepository cria o repositório.
func NewFolioRepository(tx *postgres.TxManager) *FolioRepository { return &FolioRepository{tx: tx} }

const folioColumns = `id, reservation_id, reservation_code, property_id, guest_name, source, status, currency,
	deposit_due_cents, deposit_settled_at, check_in, check_out, opened_at, closed_at`

// Create insere o folio e seus lançamentos iniciais.
func (r *FolioRepository) Create(ctx context.Context, f *domain.Folio) error {
	totals := f.Totals()
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO folios (`+folioColumns+`, total_due_cents, paid_cents, balance_cents)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		f.ID, f.ReservationID, f.ReservationCode, f.PropertyID, f.GuestName, f.Source, string(f.Status), f.Currency,
		f.DepositDueCents, f.DepositSettledAt, f.CheckIn.Time(), f.CheckOut.Time(), f.OpenedAt, f.ClosedAt,
		totals.TotalDueCents(), totals.PaidCents(), totals.BalanceCents)
	if err != nil {
		return fmt.Errorf("inserindo folio: %w", err)
	}
	return r.saveEntries(ctx, f)
}

// Save grava o cabeçalho (com os totais recalculados) e os lançamentos.
//
// Os totais ficam DESNORMALIZADOS no cabeçalho: são derivados dos
// lançamentos, mas guardá-los evita somar a tabela inteira a cada listagem.
// Como cabeçalho e lançamentos são gravados na mesma transação, nunca
// divergem.
func (r *FolioRepository) Save(ctx context.Context, f *domain.Folio) error {
	totals := f.Totals()
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE folios SET status=$2, deposit_settled_at=$3, check_in=$4, check_out=$5, closed_at=$6,
			total_due_cents=$7, paid_cents=$8, balance_cents=$9
		WHERE id=$1`,
		f.ID, string(f.Status), f.DepositSettledAt, f.CheckIn.Time(), f.CheckOut.Time(), f.ClosedAt,
		totals.TotalDueCents(), totals.PaidCents(), totals.BalanceCents)
	if err != nil {
		return fmt.Errorf("atualizando folio: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrFolioNotFound
	}
	return r.saveEntries(ctx, f)
}

// saveEntries insere os lançamentos novos e atualiza a anulação dos
// existentes. Repare que o ON CONFLICT só toca nos campos de anulação: valor,
// descrição e data de um lançamento gravado são imutáveis.
func (r *FolioRepository) saveEntries(ctx context.Context, f *domain.Folio) error {
	for _, e := range f.Entries {
		_, err := r.tx.DB(ctx).Exec(ctx, `
			INSERT INTO folio_entries (id, folio_id, property_id, kind, category, description, amount_cents, method,
				fee_cents, reference, business_date, created_at, created_by, voided_at, voided_by, void_reason)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
			ON CONFLICT (id) DO UPDATE SET voided_at = EXCLUDED.voided_at, voided_by = EXCLUDED.voided_by,
				void_reason = EXCLUDED.void_reason`,
			e.ID, f.ID, f.PropertyID, string(e.Kind), e.Category, e.Description, e.AmountCents, string(e.Method),
			e.FeeCents, e.Reference, e.BusinessDate.Time(), e.CreatedAt, e.CreatedBy, e.VoidedAt, e.VoidedBy, e.VoidReason)
		if err != nil {
			return fmt.Errorf("gravando lançamento: %w", err)
		}
	}
	return nil
}

// ByID carrega o folio e seus lançamentos.
func (r *FolioRepository) ByID(ctx context.Context, id string, forUpdate bool) (*domain.Folio, error) {
	return r.load(ctx, "id", id, forUpdate)
}

// ByReservation carrega o folio de uma reserva.
func (r *FolioRepository) ByReservation(ctx context.Context, reservationID string, forUpdate bool) (*domain.Folio, error) {
	return r.load(ctx, "reservation_id", reservationID, forUpdate)
}

func (r *FolioRepository) load(ctx context.Context, column, value string, forUpdate bool) (*domain.Folio, error) {
	query := `SELECT ` + folioColumns + ` FROM folios WHERE ` + column + ` = $1`
	if forUpdate {
		// FOR UPDATE trava a linha até o fim da transação: outra transação
		// que tente alterar o mesmo folio espera aqui.
		query += ` FOR UPDATE`
	}
	var (
		f                 domain.Folio
		status            string
		checkIn, checkOut time.Time
	)
	err := r.tx.DB(ctx).QueryRow(ctx, query, value).Scan(&f.ID, &f.ReservationID, &f.ReservationCode, &f.PropertyID,
		&f.GuestName, &f.Source, &status, &f.Currency, &f.DepositDueCents, &f.DepositSettledAt,
		&checkIn, &checkOut, &f.OpenedAt, &f.ClosedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFolioNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo folio: %w", err)
	}
	f.Status = domain.FolioStatus(status)
	f.CheckIn, f.CheckOut = kernel.DateOf(checkIn), kernel.DateOf(checkOut)

	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT id, kind, category, description, amount_cents, method, fee_cents, reference, business_date,
		       created_at, created_by, voided_at, voided_by, void_reason
		FROM folio_entries WHERE folio_id = $1 ORDER BY business_date, created_at, id`, f.ID)
	if err != nil {
		return nil, fmt.Errorf("lendo lançamentos: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			e            domain.Entry
			kind, method string
			businessDate time.Time
		)
		if err := rows.Scan(&e.ID, &kind, &e.Category, &e.Description, &e.AmountCents, &method, &e.FeeCents,
			&e.Reference, &businessDate, &e.CreatedAt, &e.CreatedBy, &e.VoidedAt, &e.VoidedBy, &e.VoidReason); err != nil {
			return nil, fmt.Errorf("lendo lançamento: %w", err)
		}
		e.Kind, e.Method, e.BusinessDate = domain.EntryKind(kind), domain.PaymentMethod(method), kernel.DateOf(businessDate)
		f.Entries = append(f.Entries, e)
	}
	return &f, rows.Err()
}

// List devolve os folios de uma propriedade com os totais já calculados.
func (r *FolioRepository) List(ctx context.Context, filter app.FolioFilter) ([]app.FolioSummary, int, error) {
	conditions := []string{"property_id = $1"}
	args := []any{filter.PropertyID}
	if filter.Status != "" {
		args = append(args, strings.ToUpper(filter.Status))
		conditions = append(conditions, fmt.Sprintf("status = $%d", len(args)))
	}
	if filter.OnlyOutstanding {
		conditions = append(conditions, "balance_cents > 0")
	}
	if query := strings.TrimSpace(filter.Query); query != "" {
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)+"%")
		conditions = append(conditions, fmt.Sprintf("(guest_name ILIKE $%d OR reservation_code ILIKE $%d)", len(args), len(args)))
	}
	where := strings.Join(conditions, " AND ")

	var total int
	if err := r.tx.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM folios WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("contando folios: %w", err)
	}

	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	args = append(args, limit, filter.Offset)
	rows, err := r.tx.DB(ctx).Query(ctx, fmt.Sprintf(`
		SELECT id, reservation_id, reservation_code, property_id, guest_name, source, status, check_in, check_out,
		       total_due_cents, paid_cents, balance_cents, deposit_due_cents, currency, opened_at
		FROM folios WHERE `+where+` ORDER BY check_in DESC, opened_at DESC LIMIT $%d OFFSET $%d`,
		len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listando folios: %w", err)
	}
	defer rows.Close()

	var summaries []app.FolioSummary
	for rows.Next() {
		var (
			s                 app.FolioSummary
			checkIn, checkOut time.Time
		)
		if err := rows.Scan(&s.ID, &s.ReservationID, &s.ReservationCode, &s.PropertyID, &s.GuestName, &s.Source,
			&s.Status, &checkIn, &checkOut, &s.TotalDueCents, &s.PaidCents, &s.BalanceCents,
			&s.DepositDueCents, &s.Currency, &s.OpenedAt); err != nil {
			return nil, 0, fmt.Errorf("lendo folio: %w", err)
		}
		s.CheckIn, s.CheckOut = kernel.DateOf(checkIn), kernel.DateOf(checkOut)
		summaries = append(summaries, s)
	}
	return summaries, total, rows.Err()
}
