package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/inventory/internal/app"
	"github.com/davidrodma/innkeep/services/inventory/internal/domain"
)

// CalendarRepository implementa app.CalendarRepository.
type CalendarRepository struct {
	tx *postgres.TxManager
}

// NewCalendarRepository cria o repositório.
func NewCalendarRepository(tx *postgres.TxManager) *CalendarRepository {
	return &CalendarRepository{tx: tx}
}

// daysQuery calcula, para cada tipo de quarto e cada data do intervalo:
// total de quartos vendáveis, quantos estão ocupados, preço e restrições.
//
// Leitura da consulta, CTE por CTE:
//   - days:     uma linha por data do intervalo (generate_series);
//   - types:    os tipos de quarto ativos da propriedade;
//   - totals:   quantos quartos ativos cada tipo tem;
//   - occupied: quantas alocações cobrem cada data (reservas, bloqueios e
//     overbookings — estes com room_id nulo);
//   - o SELECT final cruza tudo e aplica a tarifa do dia, se houver
//     (rate_overrides), ou a diária padrão do tipo.
const daysQuery = `
WITH days AS (
    SELECT d::date AS day FROM generate_series($2::date, $3::date - 1, interval '1 day') AS d
),
types AS (
    SELECT id, base_price_cents FROM room_types
    WHERE property_id = $1 AND active AND ($4::uuid IS NULL OR id = $4::uuid)
),
totals AS (
    SELECT room_type_id, count(*) AS total FROM rooms WHERE property_id = $1 AND active GROUP BY room_type_id
),
occupied AS (
    SELECT a.room_type_id, d.day, count(*) AS occupied
    FROM allocations a JOIN days d ON d.day >= a.check_in AND d.day < a.check_out
    WHERE a.property_id = $1 AND a.check_in < $3 AND a.check_out > $2
    GROUP BY a.room_type_id, d.day
)
SELECT t.id, d.day, COALESCE(tt.total, 0), COALESCE(o.occupied, 0),
       COALESCE(r.price_cents, t.base_price_cents), COALESCE(r.min_stay, 1), COALESCE(r.closed, FALSE)
FROM types t
CROSS JOIN days d
LEFT JOIN totals tt ON tt.room_type_id = t.id
LEFT JOIN occupied o ON o.room_type_id = t.id AND o.day = d.day
LEFT JOIN rate_overrides r ON r.room_type_id = t.id AND r.day = d.day
ORDER BY t.id, d.day`

// Days devolve a situação diária por tipo de quarto em [from, to).
func (r *CalendarRepository) Days(ctx context.Context, propertyID, roomTypeID string, from, to kernel.Date) (map[string][]domain.DayStatus, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, daysQuery, propertyID, from.Time(), to.Time(), nullable(roomTypeID))
	if err != nil {
		return nil, fmt.Errorf("consultando calendário: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]domain.DayStatus)
	for rows.Next() {
		var (
			roomType string
			day      time.Time
			status   domain.DayStatus
		)
		if err := rows.Scan(&roomType, &day, &status.Total, &status.Occupied, &status.PriceCents, &status.MinStay, &status.Closed); err != nil {
			return nil, fmt.Errorf("lendo calendário: %w", err)
		}
		status.Date = kernel.DateOf(day)
		result[roomType] = append(result[roomType], status)
	}
	return result, rows.Err()
}

// SetRates grava as alterações de tarifa/restrição nas datas informadas.
// Campos nulos em `change` preservam o valor atual (COALESCE).
func (r *CalendarRepository) SetRates(ctx context.Context, roomTypeID string, dates []kernel.Date, change app.RateChange) error {
	days := make([]time.Time, len(dates))
	for i, date := range dates {
		days[i] = date.Time()
	}
	// unnest transforma o array de datas em linhas: um único comando grava
	// todas as datas, em vez de um INSERT por data.
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO rate_overrides (room_type_id, day, price_cents, min_stay, closed)
		SELECT $1::uuid, d, $3::bigint, $4::int, COALESCE($5::boolean, FALSE) FROM unnest($2::date[]) AS d
		ON CONFLICT (room_type_id, day) DO UPDATE SET
			price_cents = COALESCE($3::bigint, rate_overrides.price_cents),
			min_stay    = COALESCE($4::int, rate_overrides.min_stay),
			closed      = COALESCE($5::boolean, rate_overrides.closed)`,
		roomTypeID, days, change.PriceCents, change.MinStay, change.Closed)
	if err != nil {
		return fmt.Errorf("gravando tarifas: %w", err)
	}
	return nil
}
