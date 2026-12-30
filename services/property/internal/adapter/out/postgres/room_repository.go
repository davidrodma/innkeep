package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/property/internal/domain"
)

// ---- Tipos de acomodação ----

// RoomTypeRepository implementa app.RoomTypeRepository.
type RoomTypeRepository struct {
	tx *postgres.TxManager
}

// NewRoomTypeRepository cria o repositório.
func NewRoomTypeRepository(tx *postgres.TxManager) *RoomTypeRepository {
	return &RoomTypeRepository{tx: tx}
}

const roomTypeColumns = `id, property_id, name, description, kind, max_occupancy, bed_configuration,
	base_price_cents, amenities, photo_urls, active, sort_order, created_at, updated_at`

func scanRoomType(row pgx.Row) (*domain.RoomType, error) {
	var (
		t    domain.RoomType
		kind string
	)
	err := row.Scan(&t.ID, &t.PropertyID, &t.Name, &t.Description, &kind, &t.MaxOccupancy, &t.BedConfiguration,
		&t.BasePriceCents, &t.Amenities, &t.PhotoURLs, &t.Active, &t.SortOrder, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRoomTypeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo tipo de acomodação: %w", err)
	}
	t.Kind = domain.RoomTypeKind(kind)
	return &t, nil
}

// Create insere o tipo de acomodação.
func (r *RoomTypeRepository) Create(ctx context.Context, t *domain.RoomType) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO room_types (`+roomTypeColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		t.ID, t.PropertyID, t.Name, t.Description, string(t.Kind), t.MaxOccupancy, t.BedConfiguration,
		t.BasePriceCents, t.Amenities, t.PhotoURLs, t.Active, t.SortOrder, t.CreatedAt, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("inserindo tipo de acomodação: %w", err)
	}
	return nil
}

// Update grava os campos editáveis.
func (r *RoomTypeRepository) Update(ctx context.Context, t *domain.RoomType) error {
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE room_types SET name=$2, description=$3, kind=$4, max_occupancy=$5, bed_configuration=$6,
			base_price_cents=$7, amenities=$8, photo_urls=$9, active=$10, sort_order=$11, updated_at=$12
		WHERE id=$1`,
		t.ID, t.Name, t.Description, string(t.Kind), t.MaxOccupancy, t.BedConfiguration,
		t.BasePriceCents, t.Amenities, t.PhotoURLs, t.Active, t.SortOrder, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("atualizando tipo de acomodação: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrRoomTypeNotFound
	}
	return nil
}

// ByID busca por ID.
func (r *RoomTypeRepository) ByID(ctx context.Context, id string) (*domain.RoomType, error) {
	return scanRoomType(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+roomTypeColumns+` FROM room_types WHERE id = $1`, id))
}

// ListByProperty lista os tipos de uma propriedade na ordem de exibição.
func (r *RoomTypeRepository) ListByProperty(ctx context.Context, propertyID string, onlyActive bool) ([]*domain.RoomType, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT `+roomTypeColumns+` FROM room_types
		WHERE property_id = $1 AND ($2 = FALSE OR active) ORDER BY sort_order, name`, propertyID, onlyActive)
	if err != nil {
		return nil, fmt.Errorf("listando tipos de acomodação: %w", err)
	}
	defer rows.Close()

	var roomTypes []*domain.RoomType
	for rows.Next() {
		roomType, err := scanRoomType(rows)
		if err != nil {
			return nil, err
		}
		roomTypes = append(roomTypes, roomType)
	}
	return roomTypes, rows.Err()
}

// ---- Quartos ----

// RoomRepository implementa app.RoomRepository.
type RoomRepository struct {
	tx *postgres.TxManager
}

// NewRoomRepository cria o repositório.
func NewRoomRepository(tx *postgres.TxManager) *RoomRepository { return &RoomRepository{tx: tx} }

const roomColumns = `id, property_id, room_type_id, name, floor, notes, active, housekeeping, created_at, updated_at`

func scanRoom(row pgx.Row) (*domain.Room, error) {
	var (
		room         domain.Room
		housekeeping string
	)
	err := row.Scan(&room.ID, &room.PropertyID, &room.RoomTypeID, &room.Name, &room.Floor, &room.Notes,
		&room.Active, &housekeeping, &room.CreatedAt, &room.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRoomNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo quarto: %w", err)
	}
	room.Housekeeping = domain.HousekeepingStatus(housekeeping)
	return &room, nil
}

// Create insere o quarto. Nome repetido na propriedade vira ErrRoomNameTaken.
func (r *RoomRepository) Create(ctx context.Context, room *domain.Room) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO rooms (`+roomColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		room.ID, room.PropertyID, room.RoomTypeID, room.Name, room.Floor, room.Notes,
		room.Active, string(room.Housekeeping), room.CreatedAt, room.UpdatedAt)
	if postgres.IsUniqueViolation(err) {
		return domain.ErrRoomNameTaken
	}
	if err != nil {
		return fmt.Errorf("inserindo quarto: %w", err)
	}
	return nil
}

// Update grava os campos editáveis.
func (r *RoomRepository) Update(ctx context.Context, room *domain.Room) error {
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE rooms SET room_type_id=$2, name=$3, floor=$4, notes=$5, active=$6, housekeeping=$7, updated_at=$8
		WHERE id=$1`,
		room.ID, room.RoomTypeID, room.Name, room.Floor, room.Notes, room.Active, string(room.Housekeeping), room.UpdatedAt)
	if postgres.IsUniqueViolation(err) {
		return domain.ErrRoomNameTaken
	}
	if err != nil {
		return fmt.Errorf("atualizando quarto: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrRoomNotFound
	}
	return nil
}

// ByID busca por ID.
func (r *RoomRepository) ByID(ctx context.Context, id string) (*domain.Room, error) {
	return scanRoom(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms WHERE id = $1`, id))
}

// ListByProperty lista os quartos de uma propriedade.
func (r *RoomRepository) ListByProperty(ctx context.Context, propertyID string) ([]*domain.Room, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT `+roomColumns+` FROM rooms WHERE property_id = $1
		ORDER BY length(name), name`, propertyID)
	if err != nil {
		return nil, fmt.Errorf("listando quartos: %w", err)
	}
	defer rows.Close()

	var rooms []*domain.Room
	for rows.Next() {
		room, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		rooms = append(rooms, room)
	}
	return rooms, rows.Err()
}
