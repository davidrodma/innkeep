package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/inventory/internal/domain"
)

// AllocationRepository implementa app.AllocationRepository.
type AllocationRepository struct {
	tx *postgres.TxManager
}

// NewAllocationRepository cria o repositório.
func NewAllocationRepository(tx *postgres.TxManager) *AllocationRepository {
	return &AllocationRepository{tx: tx}
}

const allocationSelect = `
	SELECT a.id, a.property_id, a.room_type_id, a.room_id::text, COALESCE(r.name, ''), a.reservation_id::text,
	       a.kind, a.check_in, a.check_out, a.reason, a.created_at
	FROM allocations a LEFT JOIN rooms r ON r.id = a.room_id`

func scanAllocation(row pgx.Row) (*domain.Allocation, error) {
	var (
		a                 domain.Allocation
		roomID, reservaID *string
		kind              string
		checkIn, checkOut time.Time
	)
	err := row.Scan(&a.ID, &a.PropertyID, &a.RoomTypeID, &roomID, &a.RoomName, &reservaID,
		&kind, &checkIn, &checkOut, &a.Reason, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAllocationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo alocação: %w", err)
	}
	if roomID != nil {
		a.RoomID = *roomID
	}
	if reservaID != nil {
		a.ReservationID = *reservaID
	}
	a.Kind = domain.AllocationKind(kind)
	if a.Stay, err = kernel.NewStayPeriod(kernel.DateOf(checkIn), kernel.DateOf(checkOut)); err != nil {
		return nil, fmt.Errorf("período inválido na alocação %s: %w", a.ID, err)
	}
	return &a, nil
}

// nullable converte "" em NULL para colunas UUID opcionais.
func nullable(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// Insert grava a alocação.
//
// Se o quarto já estiver ocupado em alguma noite do período, a restrição
// EXCLUDE `allocations_no_overlap` rejeita a linha (SQLSTATE 23P01) e o erro
// vira domain.ErrRoomTaken. É o PostgreSQL — e não o código da aplicação —
// que garante a regra "um quarto, uma reserva por noite", inclusive sob
// concorrência e com várias réplicas do serviço.
func (r *AllocationRepository) Insert(ctx context.Context, a domain.Allocation) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO allocations (id, property_id, room_type_id, room_id, reservation_id, kind, check_in, check_out, reason, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		a.ID, a.PropertyID, a.RoomTypeID, nullable(a.RoomID), nullable(a.ReservationID), string(a.Kind),
		a.Stay.CheckIn().Time(), a.Stay.CheckOut().Time(), a.Reason, a.CreatedAt)
	return mapAllocationError(err, "inserindo alocação")
}

// Update muda quarto, tipo e/ou datas de uma alocação.
func (r *AllocationRepository) Update(ctx context.Context, a domain.Allocation) error {
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE allocations SET room_type_id = $2, room_id = $3, check_in = $4, check_out = $5 WHERE id = $1`,
		a.ID, a.RoomTypeID, nullable(a.RoomID), a.Stay.CheckIn().Time(), a.Stay.CheckOut().Time())
	if err != nil {
		return mapAllocationError(err, "atualizando alocação")
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrAllocationNotFound
	}
	return nil
}

// Delete remove a alocação.
func (r *AllocationRepository) Delete(ctx context.Context, id string) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `DELETE FROM allocations WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("removendo alocação: %w", err)
	}
	return nil
}

// ByID busca por ID.
func (r *AllocationRepository) ByID(ctx context.Context, id string) (*domain.Allocation, error) {
	return scanAllocation(r.tx.DB(ctx).QueryRow(ctx, allocationSelect+` WHERE a.id = $1`, id))
}

// ByReservation busca a alocação de uma reserva.
func (r *AllocationRepository) ByReservation(ctx context.Context, reservationID string) (*domain.Allocation, error) {
	return scanAllocation(r.tx.DB(ctx).QueryRow(ctx, allocationSelect+` WHERE a.reservation_id = $1`, reservationID))
}

// FreeRooms lista os quartos ativos do tipo sem nenhuma ocupação que
// sobreponha o período. Dois períodos [a, b) e [c, d) se sobrepõem quando
// a < d e c < b.
func (r *AllocationRepository) FreeRooms(ctx context.Context, roomTypeID string, stay kernel.StayPeriod, excludeID string) ([]domain.Room, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT r.id, r.property_id, r.room_type_id, r.name, r.active
		FROM rooms r
		WHERE r.room_type_id = $1 AND r.active
		  AND NOT EXISTS (
		      SELECT 1 FROM allocations a
		      WHERE a.room_id = r.id AND a.check_in < $3 AND a.check_out > $2
		        AND ($4::uuid IS NULL OR a.id <> $4::uuid)
		  )
		ORDER BY length(r.name), r.name`,
		roomTypeID, stay.CheckIn().Time(), stay.CheckOut().Time(), nullable(excludeID))
	if err != nil {
		return nil, fmt.Errorf("buscando quartos livres: %w", err)
	}
	defer rows.Close()

	var rooms []domain.Room
	for rows.Next() {
		room, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		rooms = append(rooms, *room)
	}
	return rooms, rows.Err()
}

// List devolve as alocações que tocam [from, to). kind vazio = todas.
func (r *AllocationRepository) List(ctx context.Context, propertyID string, from, to kernel.Date, kind domain.AllocationKind) ([]domain.Allocation, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, allocationSelect+`
		WHERE a.property_id = $1 AND a.check_in < $3 AND a.check_out > $2 AND ($4 = '' OR a.kind = $4)
		ORDER BY a.check_in, a.id`,
		propertyID, from.Time(), to.Time(), string(kind))
	if err != nil {
		return nil, fmt.Errorf("listando alocações: %w", err)
	}
	defer rows.Close()

	var allocations []domain.Allocation
	for rows.Next() {
		allocation, err := scanAllocation(rows)
		if err != nil {
			return nil, err
		}
		allocations = append(allocations, *allocation)
	}
	return allocations, rows.Err()
}

func mapAllocationError(err error, action string) error {
	switch {
	case err == nil:
		return nil
	case postgres.IsExclusionViolation(err):
		return domain.ErrRoomTaken
	default:
		return fmt.Errorf("%s: %w", action, err)
	}
}
