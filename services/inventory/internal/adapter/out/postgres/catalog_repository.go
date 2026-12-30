// Package postgres contém os adaptadores de saída do inventário para o
// PostgreSQL.
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/inventory/internal/domain"
)

// CatalogRepository implementa app.CatalogRepository.
type CatalogRepository struct {
	tx *postgres.TxManager
}

// NewCatalogRepository cria o repositório.
func NewCatalogRepository(tx *postgres.TxManager) *CatalogRepository {
	return &CatalogRepository{tx: tx}
}

const roomTypeColumns = `id, property_id, name, max_occupancy, base_price_cents, currency, active`

func scanRoomType(row pgx.Row) (*domain.RoomType, error) {
	var t domain.RoomType
	err := row.Scan(&t.ID, &t.PropertyID, &t.Name, &t.MaxOccupancy, &t.BasePriceCents, &t.Currency, &t.Active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRoomTypeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo tipo de acomodação: %w", err)
	}
	return &t, nil
}

// RoomType busca um tipo de acomodação.
func (r *CatalogRepository) RoomType(ctx context.Context, id string) (*domain.RoomType, error) {
	return scanRoomType(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+roomTypeColumns+` FROM room_types WHERE id = $1`, id))
}

// RoomTypes lista os tipos de uma propriedade.
func (r *CatalogRepository) RoomTypes(ctx context.Context, propertyID string) ([]domain.RoomType, error) {
	rows, err := r.tx.DB(ctx).Query(ctx,
		`SELECT `+roomTypeColumns+` FROM room_types WHERE property_id = $1 ORDER BY name`, propertyID)
	if err != nil {
		return nil, fmt.Errorf("listando tipos de acomodação: %w", err)
	}
	defer rows.Close()
	var roomTypes []domain.RoomType
	for rows.Next() {
		roomType, err := scanRoomType(rows)
		if err != nil {
			return nil, err
		}
		roomTypes = append(roomTypes, *roomType)
	}
	return roomTypes, rows.Err()
}

// UpsertRoomType insere ou atualiza e devolve o estado anterior.
//
// "Upsert" (INSERT ... ON CONFLICT DO UPDATE) torna a aplicação do evento
// idempotente: receber duas vezes o mesmo "tipo de quarto definido" deixa o
// banco exatamente no mesmo estado.
func (r *CatalogRepository) UpsertRoomType(ctx context.Context, t domain.RoomType) (*domain.RoomType, error) {
	previous, err := r.RoomType(ctx, t.ID)
	if err != nil && !errors.Is(err, domain.ErrRoomTypeNotFound) {
		return nil, err
	}
	_, err = r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO room_types (`+roomTypeColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, max_occupancy = EXCLUDED.max_occupancy,
			base_price_cents = EXCLUDED.base_price_cents, currency = EXCLUDED.currency, active = EXCLUDED.active`,
		t.ID, t.PropertyID, t.Name, t.MaxOccupancy, t.BasePriceCents, t.Currency, t.Active)
	if err != nil {
		return nil, fmt.Errorf("gravando tipo de acomodação: %w", err)
	}
	return previous, nil
}

const roomColumns = `id, property_id, room_type_id, name, active`

func scanRoom(row pgx.Row) (*domain.Room, error) {
	var room domain.Room
	err := row.Scan(&room.ID, &room.PropertyID, &room.RoomTypeID, &room.Name, &room.Active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRoomNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo quarto: %w", err)
	}
	return &room, nil
}

// Room busca um quarto.
func (r *CatalogRepository) Room(ctx context.Context, id string) (*domain.Room, error) {
	return scanRoom(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms WHERE id = $1`, id))
}

// UpsertRoom insere ou atualiza e devolve o estado anterior.
func (r *CatalogRepository) UpsertRoom(ctx context.Context, room domain.Room) (*domain.Room, error) {
	previous, err := r.Room(ctx, room.ID)
	if err != nil && !errors.Is(err, domain.ErrRoomNotFound) {
		return nil, err
	}
	_, err = r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO rooms (`+roomColumns+`) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (id) DO UPDATE SET room_type_id = EXCLUDED.room_type_id, name = EXCLUDED.name, active = EXCLUDED.active`,
		room.ID, room.PropertyID, room.RoomTypeID, room.Name, room.Active)
	if err != nil {
		return nil, fmt.Errorf("gravando quarto: %w", err)
	}
	return previous, nil
}
