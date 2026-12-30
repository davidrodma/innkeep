package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/billing/internal/app"
	"github.com/davidrodma/innkeep/services/billing/internal/domain"
)

// FinanceRepository implementa app.FinanceRepository.
type FinanceRepository struct {
	tx *postgres.TxManager
}

// NewFinanceRepository cria o repositório.
func NewFinanceRepository(tx *postgres.TxManager) *FinanceRepository {
	return &FinanceRepository{tx: tx}
}

// ---- Taxas ----

// FeeRules devolve as taxas definidas para a propriedade.
func (r *FinanceRepository) FeeRules(ctx context.Context, propertyID string) ([]domain.FeeRule, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `SELECT method, bps FROM fee_rules WHERE property_id = $1`, propertyID)
	if err != nil {
		return nil, fmt.Errorf("lendo taxas: %w", err)
	}
	defer rows.Close()
	var rules []domain.FeeRule
	for rows.Next() {
		rule := domain.FeeRule{PropertyID: propertyID}
		var method string
		if err := rows.Scan(&method, &rule.Bps); err != nil {
			return nil, err
		}
		rule.Method = domain.PaymentMethod(method)
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}

// SetFeeRule grava a taxa de uma forma de pagamento.
func (r *FinanceRepository) SetFeeRule(ctx context.Context, rule domain.FeeRule) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO fee_rules (property_id, method, bps) VALUES ($1, $2, $3)
		ON CONFLICT (property_id, method) DO UPDATE SET bps = EXCLUDED.bps`,
		rule.PropertyID, string(rule.Method), rule.Bps)
	if err != nil {
		return fmt.Errorf("gravando taxa: %w", err)
	}
	return nil
}

// ---- Despesas ----

const expenseColumns = `id, property_id, category, description, supplier, amount_cents, due_date, status, paid_on, method, created_by, created_at`

func scanExpense(row pgx.Row) (*domain.Expense, error) {
	var (
		e              domain.Expense
		status, method string
		dueDate        time.Time
		paidOn         *time.Time
	)
	err := row.Scan(&e.ID, &e.PropertyID, &e.Category, &e.Description, &e.Supplier, &e.AmountCents,
		&dueDate, &status, &paidOn, &method, &e.CreatedBy, &e.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrExpenseNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo despesa: %w", err)
	}
	e.Status, e.Method, e.DueDate = domain.ExpenseStatus(status), domain.PaymentMethod(method), kernel.DateOf(dueDate)
	if paidOn != nil {
		e.PaidOn = kernel.DateOf(*paidOn)
	}
	return &e, nil
}

func nullableDate(date kernel.Date) *time.Time {
	if date.IsZero() {
		return nil
	}
	t := date.Time()
	return &t
}

// CreateExpense insere a despesa.
func (r *FinanceRepository) CreateExpense(ctx context.Context, e *domain.Expense) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO expenses (`+expenseColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		e.ID, e.PropertyID, e.Category, e.Description, e.Supplier, e.AmountCents, e.DueDate.Time(),
		string(e.Status), nullableDate(e.PaidOn), string(e.Method), e.CreatedBy, e.CreatedAt)
	if err != nil {
		return fmt.Errorf("inserindo despesa: %w", err)
	}
	return nil
}

// UpdateExpense grava os dados e a situação da despesa.
func (r *FinanceRepository) UpdateExpense(ctx context.Context, e *domain.Expense) error {
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE expenses SET category=$2, description=$3, supplier=$4, amount_cents=$5, due_date=$6,
			status=$7, paid_on=$8, method=$9 WHERE id=$1`,
		e.ID, e.Category, e.Description, e.Supplier, e.AmountCents, e.DueDate.Time(),
		string(e.Status), nullableDate(e.PaidOn), string(e.Method))
	if err != nil {
		return fmt.Errorf("atualizando despesa: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrExpenseNotFound
	}
	return nil
}

// DeleteExpense apaga a despesa.
func (r *FinanceRepository) DeleteExpense(ctx context.Context, id string) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `DELETE FROM expenses WHERE id = $1`, id)
	return err
}

// Expense busca por ID.
func (r *FinanceRepository) Expense(ctx context.Context, id string) (*domain.Expense, error) {
	return scanExpense(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+expenseColumns+` FROM expenses WHERE id = $1`, id))
}

// Expenses lista as despesas com vencimento em [From, To).
func (r *FinanceRepository) Expenses(ctx context.Context, f app.ExpenseFilter) ([]*domain.Expense, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT `+expenseColumns+` FROM expenses
		WHERE property_id = $1 AND ($2 = '' OR status = $2)
		  AND ($3::date IS NULL OR due_date >= $3::date) AND ($4::date IS NULL OR due_date < $4::date)
		ORDER BY due_date DESC, created_at DESC`,
		f.PropertyID, f.Status, nullableDate(f.From), nullableDate(f.To))
	if err != nil {
		return nil, fmt.Errorf("listando despesas: %w", err)
	}
	defer rows.Close()
	var expenses []*domain.Expense
	for rows.Next() {
		expense, err := scanExpense(rows)
		if err != nil {
			return nil, err
		}
		expenses = append(expenses, expense)
	}
	return expenses, rows.Err()
}

// ---- Caixa ----

// AddCashMovement registra um movimento de caixa.
func (r *FinanceRepository) AddCashMovement(ctx context.Context, m *domain.CashMovement) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO cash_movements (id, property_id, kind, amount_cents, reason, ref_type, ref_id, occurred_on, created_by, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		m.ID, m.PropertyID, string(m.Kind), m.AmountCents, m.Reason, m.RefType, m.RefID, m.OccurredOn.Time(), m.CreatedBy, m.CreatedAt)
	if err != nil {
		return fmt.Errorf("inserindo movimento de caixa: %w", err)
	}
	return nil
}

// CashMovements lista os movimentos do período [from, to).
func (r *FinanceRepository) CashMovements(ctx context.Context, propertyID string, from, to kernel.Date) ([]*domain.CashMovement, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT id, property_id, kind, amount_cents, reason, ref_type, ref_id, occurred_on, created_by, created_at
		FROM cash_movements WHERE property_id = $1 AND occurred_on >= $2 AND occurred_on < $3
		ORDER BY occurred_on DESC, created_at DESC`, propertyID, from.Time(), to.Time())
	if err != nil {
		return nil, fmt.Errorf("listando movimentos de caixa: %w", err)
	}
	defer rows.Close()
	var movements []*domain.CashMovement
	for rows.Next() {
		var (
			m    domain.CashMovement
			kind string
			on   time.Time
		)
		if err := rows.Scan(&m.ID, &m.PropertyID, &kind, &m.AmountCents, &m.Reason, &m.RefType, &m.RefID, &on, &m.CreatedBy, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Kind, m.OccurredOn = domain.CashKind(kind), kernel.DateOf(on)
		movements = append(movements, &m)
	}
	return movements, rows.Err()
}

// ---- Relatório ----

// Report calcula o relatório financeiro do período [from, to).
//
// São várias consultas agregadas pequenas, em vez de uma consulta gigante:
// cada uma responde a uma pergunta e pode ser lida (e otimizada) sozinha.
// Lançamentos anulados (voided_at) nunca entram nas somas.
func (r *FinanceRepository) Report(ctx context.Context, propertyID string, from, to kernel.Date) (*app.Report, error) {
	db := r.tx.DB(ctx)
	report := &app.Report{From: from, To: to,
		ByMethod: []app.MethodTotal{}, BySource: []app.SourceTotal{}, ByCategory: []app.CategoryTotal{}, Daily: []app.DailyTotal{}}
	args := []any{propertyID, from.Time(), to.Time()}
	const period = `property_id = $1 AND voided_at IS NULL AND business_date >= $2 AND business_date < $3`

	// 1. Totais recebidos, taxas e devoluções.
	err := db.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_cents) FILTER (WHERE kind = 'PAYMENT'), 0),
		       COALESCE(SUM(fee_cents)    FILTER (WHERE kind = 'PAYMENT'), 0),
		       COALESCE(SUM(amount_cents) FILTER (WHERE kind = 'REFUND'), 0)
		FROM folio_entries WHERE `+period, args...).Scan(&report.GrossCents, &report.FeesCents, &report.RefundsCents)
	if err != nil {
		return nil, fmt.Errorf("relatório: totais: %w", err)
	}
	report.NetCents = report.GrossCents - report.FeesCents - report.RefundsCents

	// 2. Por forma de pagamento.
	rows, err := db.Query(ctx, `
		SELECT method, count(*), SUM(amount_cents), SUM(fee_cents)
		FROM folio_entries WHERE kind = 'PAYMENT' AND `+period+` GROUP BY method ORDER BY SUM(amount_cents) DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("relatório: por forma de pagamento: %w", err)
	}
	for rows.Next() {
		var m app.MethodTotal
		if err := rows.Scan(&m.Method, &m.Count, &m.GrossCents, &m.FeesCents); err != nil {
			rows.Close()
			return nil, err
		}
		m.NetCents = m.GrossCents - m.FeesCents
		report.ByMethod = append(report.ByMethod, m)
	}
	rows.Close()

	// 3. Por canal de venda (o canal está no cabeçalho do folio).
	rows, err = db.Query(ctx, `
		SELECT f.source, SUM(e.amount_cents), SUM(e.fee_cents)
		FROM folio_entries e JOIN folios f ON f.id = e.folio_id
		WHERE e.kind = 'PAYMENT' AND e.property_id = $1 AND e.voided_at IS NULL
		  AND e.business_date >= $2 AND e.business_date < $3
		GROUP BY f.source ORDER BY SUM(e.amount_cents) DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("relatório: por canal: %w", err)
	}
	for rows.Next() {
		var s app.SourceTotal
		if err := rows.Scan(&s.Source, &s.GrossCents, &s.FeesCents); err != nil {
			rows.Close()
			return nil, err
		}
		s.NetCents = s.GrossCents - s.FeesCents
		report.BySource = append(report.BySource, s)
	}
	rows.Close()

	// 4. Despesas: pagas no período e pendentes com vencimento até o fim dele.
	err = db.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_cents) FILTER (WHERE status = 'PAID' AND paid_on >= $2 AND paid_on < $3), 0),
		       COALESCE(SUM(amount_cents) FILTER (WHERE status = 'PENDING' AND due_date < $3), 0)
		FROM expenses WHERE property_id = $1`, args...).Scan(&report.ExpensesPaidCents, &report.ExpensesPendingCents)
	if err != nil {
		return nil, fmt.Errorf("relatório: despesas: %w", err)
	}
	report.ResultCents = report.NetCents - report.ExpensesPaidCents

	rows, err = db.Query(ctx, `
		SELECT category, SUM(amount_cents) FROM expenses
		WHERE property_id = $1 AND status = 'PAID' AND paid_on >= $2 AND paid_on < $3
		GROUP BY category ORDER BY SUM(amount_cents) DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("relatório: despesas por categoria: %w", err)
	}
	for rows.Next() {
		var c app.CategoryTotal
		if err := rows.Scan(&c.Category, &c.AmountCents); err != nil {
			rows.Close()
			return nil, err
		}
		report.ByCategory = append(report.ByCategory, c)
	}
	rows.Close()

	// 5. A receber: saldo positivo das contas em aberto (posição de hoje).
	err = db.QueryRow(ctx, `
		SELECT COALESCE(SUM(balance_cents), 0) FROM folios
		WHERE property_id = $1 AND status = 'OPEN' AND balance_cents > 0`, propertyID).Scan(&report.ReceivablesCents)
	if err != nil {
		return nil, fmt.Errorf("relatório: a receber: %w", err)
	}

	// 6. Série diária: generate_series garante uma linha por dia, mesmo nos
	//    dias sem nenhum movimento (o gráfico não fica com buracos).
	rows, err = db.Query(ctx, `
		WITH days AS (SELECT d::date AS day FROM generate_series($2::date, $3::date - 1, interval '1 day') AS d),
		income AS (
		    SELECT business_date AS day,
		           SUM(amount_cents) FILTER (WHERE kind = 'PAYMENT') AS gross,
		           SUM(fee_cents)    FILTER (WHERE kind = 'PAYMENT') AS fees,
		           SUM(amount_cents) FILTER (WHERE kind = 'REFUND')  AS refunds
		    FROM folio_entries WHERE `+period+` GROUP BY business_date
		),
		spent AS (
		    SELECT paid_on AS day, SUM(amount_cents) AS amount FROM expenses
		    WHERE property_id = $1 AND status = 'PAID' AND paid_on >= $2 AND paid_on < $3 GROUP BY paid_on
		)
		SELECT days.day, COALESCE(income.gross, 0),
		       COALESCE(income.gross, 0) - COALESCE(income.fees, 0) - COALESCE(income.refunds, 0),
		       COALESCE(spent.amount, 0)
		FROM days LEFT JOIN income ON income.day = days.day LEFT JOIN spent ON spent.day = days.day
		ORDER BY days.day`, args...)
	if err != nil {
		return nil, fmt.Errorf("relatório: série diária: %w", err)
	}
	for rows.Next() {
		var (
			d   app.DailyTotal
			day time.Time
		)
		if err := rows.Scan(&day, &d.GrossCents, &d.NetCents, &d.ExpensesCents); err != nil {
			rows.Close()
			return nil, err
		}
		d.Date = kernel.DateOf(day)
		report.Daily = append(report.Daily, d)
	}
	rows.Close()

	// 7. Caixa em espécie: saldo anterior e movimento do período.
	err = db.QueryRow(ctx, `
		SELECT COALESCE(SUM(CASE WHEN kind = 'IN' THEN amount_cents ELSE -amount_cents END) FILTER (WHERE occurred_on < $2), 0),
		       COALESCE(SUM(amount_cents) FILTER (WHERE kind = 'IN'  AND occurred_on >= $2 AND occurred_on < $3), 0),
		       COALESCE(SUM(amount_cents) FILTER (WHERE kind = 'OUT' AND occurred_on >= $2 AND occurred_on < $3), 0)
		FROM cash_movements WHERE property_id = $1`, args...).
		Scan(&report.Cash.OpeningCents, &report.Cash.InCents, &report.Cash.OutCents)
	if err != nil {
		return nil, fmt.Errorf("relatório: caixa: %w", err)
	}
	report.Cash.ClosingCents = report.Cash.OpeningCents + report.Cash.InCents - report.Cash.OutCents
	return report, nil
}
