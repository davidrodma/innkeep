// Package postgres contém o adaptador de saída do serviço de canais para o
// PostgreSQL.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/fieldcrypt"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/channel/internal/app"
	"github.com/davidrodma/innkeep/services/channel/internal/domain"
)

// pullLockKey identifica a trava que elege a réplica que busca reservas.
const pullLockKey int64 = 7266354

// Repository implementa app.Repository.
type Repository struct {
	tx     *postgres.TxManager
	cipher *fieldcrypt.Cipher
}

// NewRepository cria o repositório. As credenciais dos canais são cifradas
// com `cipher` antes de irem para o banco.
func NewRepository(tx *postgres.TxManager, cipher *fieldcrypt.Cipher) *Repository {
	return &Repository{tx: tx, cipher: cipher}
}

// ---- Conexões ----

const connectionColumns = `id, property_id, channel, mode, name, external_property_id, credentials_enc, base_url,
	active, last_push_at, last_pull_at, last_error, created_at, updated_at`

func (r *Repository) scanConnection(row pgx.Row) (*domain.Connection, error) {
	var (
		c             domain.Connection
		channel, mode string
		credentials   []byte
	)
	err := row.Scan(&c.ID, &c.PropertyID, &channel, &mode, &c.Name, &c.ExternalPropertyID, &credentials, &c.BaseURL,
		&c.Active, &c.LastPushAt, &c.LastPullAt, &c.LastError, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrConnectionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo conexão: %w", err)
	}
	c.Channel, c.Mode = domain.Channel(channel), domain.Mode(mode)
	if len(credentials) > 0 {
		plain, err := r.cipher.Decrypt(credentials)
		if err != nil {
			return nil, fmt.Errorf("decifrando credenciais da conexão %s: %w", c.ID, err)
		}
		if err := json.Unmarshal([]byte(plain), &c.Credentials); err != nil {
			return nil, fmt.Errorf("credenciais inválidas na conexão %s: %w", c.ID, err)
		}
	}
	return &c, nil
}

func (r *Repository) encryptCredentials(credentials domain.Credentials) ([]byte, error) {
	if credentials.Empty() {
		return nil, nil
	}
	// O JSON com as credenciais existe só em memória: é cifrado (AES-256-GCM)
	// logo abaixo, antes de ir para o banco.
	plain, err := json.Marshal(credentials) //nolint:gosec // G117: ver o comentário acima
	if err != nil {
		return nil, err
	}
	return r.cipher.Encrypt(string(plain))
}

// CreateConnection insere a conexão.
func (r *Repository) CreateConnection(ctx context.Context, c *domain.Connection) error {
	credentials, err := r.encryptCredentials(c.Credentials)
	if err != nil {
		return err
	}
	_, err = r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO connections (`+connectionColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		c.ID, c.PropertyID, string(c.Channel), string(c.Mode), c.Name, c.ExternalPropertyID, credentials, c.BaseURL,
		c.Active, c.LastPushAt, c.LastPullAt, c.LastError, c.CreatedAt, c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("inserindo conexão: %w", err)
	}
	return nil
}

// UpdateConnection grava os dados editáveis da conexão.
func (r *Repository) UpdateConnection(ctx context.Context, c *domain.Connection) error {
	credentials, err := r.encryptCredentials(c.Credentials)
	if err != nil {
		return err
	}
	tag, err := r.tx.DB(ctx).Exec(ctx, `
		UPDATE connections SET name=$2, external_property_id=$3, credentials_enc=$4, base_url=$5, active=$6, updated_at=$7
		WHERE id=$1`, c.ID, c.Name, c.ExternalPropertyID, credentials, c.BaseURL, c.Active, c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("atualizando conexão: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrConnectionNotFound
	}
	return nil
}

// DeleteConnection remove a conexão (mapeamentos e histórico vão junto, por
// ON DELETE CASCADE).
func (r *Repository) DeleteConnection(ctx context.Context, id string) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `DELETE FROM connections WHERE id = $1`, id)
	return err
}

// Connection busca por ID.
func (r *Repository) Connection(ctx context.Context, id string) (*domain.Connection, error) {
	return r.scanConnection(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+connectionColumns+` FROM connections WHERE id = $1`, id))
}

// Connections lista as conexões de uma propriedade.
func (r *Repository) Connections(ctx context.Context, propertyID string) ([]*domain.Connection, error) {
	return r.listConnections(ctx, `WHERE property_id = $1 ORDER BY created_at`, propertyID)
}

// ActiveConnections lista todas as conexões ativas.
func (r *Repository) ActiveConnections(ctx context.Context) ([]*domain.Connection, error) {
	return r.listConnections(ctx, `WHERE active ORDER BY created_at`)
}

func (r *Repository) listConnections(ctx context.Context, where string, args ...any) ([]*domain.Connection, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `SELECT `+connectionColumns+` FROM connections `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("listando conexões: %w", err)
	}
	defer rows.Close()
	var connections []*domain.Connection
	for rows.Next() {
		connection, err := r.scanConnection(rows)
		if err != nil {
			return nil, err
		}
		connections = append(connections, connection)
	}
	return connections, rows.Err()
}

// MarkPush registra o resultado do último envio ao canal.
func (r *Repository) MarkPush(ctx context.Context, id string, at time.Time, lastError string) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `UPDATE connections SET last_push_at = $2, last_error = $3 WHERE id = $1`, id, at, lastError)
	return err
}

// MarkPull registra o resultado da última busca de reservas.
func (r *Repository) MarkPull(ctx context.Context, id string, at time.Time, lastError string) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `UPDATE connections SET last_pull_at = $2, last_error = $3 WHERE id = $1`, id, at, lastError)
	return err
}

// ---- Mapeamentos ----

const mappingColumns = `id, connection_id, property_id, room_type_id, external_room_id, external_rate_id,
	ical_import_url, ical_export_token, created_at`

func scanMapping(row pgx.Row) (*domain.Mapping, error) {
	var m domain.Mapping
	err := row.Scan(&m.ID, &m.ConnectionID, &m.PropertyID, &m.RoomTypeID, &m.ExternalRoomID, &m.ExternalRateID,
		&m.ICalImportURL, &m.ICalExportToken, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMappingNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lendo mapeamento: %w", err)
	}
	return &m, nil
}

// CreateMapping insere o mapeamento.
func (r *Repository) CreateMapping(ctx context.Context, m *domain.Mapping) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO mappings (`+mappingColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		m.ID, m.ConnectionID, m.PropertyID, m.RoomTypeID, m.ExternalRoomID, m.ExternalRateID,
		m.ICalImportURL, m.ICalExportToken, m.CreatedAt)
	if postgres.IsUniqueViolation(err) {
		return domain.ErrMappingExists
	}
	if err != nil {
		return fmt.Errorf("inserindo mapeamento: %w", err)
	}
	return nil
}

// DeleteMapping remove o mapeamento.
func (r *Repository) DeleteMapping(ctx context.Context, id string) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `DELETE FROM mappings WHERE id = $1`, id)
	return err
}

// Mapping busca por ID.
func (r *Repository) Mapping(ctx context.Context, id string) (*domain.Mapping, error) {
	return scanMapping(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+mappingColumns+` FROM mappings WHERE id = $1`, id))
}

// MappingByToken busca pelo token do calendário exportado.
func (r *Repository) MappingByToken(ctx context.Context, token string) (*domain.Mapping, error) {
	return scanMapping(r.tx.DB(ctx).QueryRow(ctx, `SELECT `+mappingColumns+` FROM mappings WHERE ical_export_token = $1`, token))
}

// MappingsByConnection lista os mapeamentos de uma conexão.
func (r *Repository) MappingsByConnection(ctx context.Context, connectionID string) ([]domain.Mapping, error) {
	return r.listMappings(ctx, `WHERE connection_id = $1 ORDER BY created_at`, connectionID)
}

// MappingsByRoomType lista os mapeamentos de um tipo de quarto.
func (r *Repository) MappingsByRoomType(ctx context.Context, roomTypeID string) ([]domain.Mapping, error) {
	return r.listMappings(ctx, `WHERE room_type_id = $1 ORDER BY created_at`, roomTypeID)
}

func (r *Repository) listMappings(ctx context.Context, where string, arg any) ([]domain.Mapping, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `SELECT `+mappingColumns+` FROM mappings `+where, arg)
	if err != nil {
		return nil, fmt.Errorf("listando mapeamentos: %w", err)
	}
	defer rows.Close()
	var mappings []domain.Mapping
	for rows.Next() {
		mapping, err := scanMapping(rows)
		if err != nil {
			return nil, err
		}
		mappings = append(mappings, *mapping)
	}
	return mappings, rows.Err()
}

// ---- Retrato da disponibilidade ----

// SaveAvailability grava a disponibilidade recebida por evento.
func (r *Repository) SaveAvailability(ctx context.Context, roomTypeID string, days []domain.DayAvailability) error {
	if len(days) == 0 {
		return nil
	}
	dates := make([]time.Time, len(days))
	available := make([]int32, len(days))
	for i, day := range days {
		dates[i], available[i] = day.Date.Time(), int32(day.Available)
	}
	// unnest com dois arrays "em paralelo": grava todas as datas em um comando.
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO availability_snapshot (room_type_id, day, available, updated_at)
		SELECT $1::uuid, d, a, now() FROM unnest($2::date[], $3::int[]) AS t(d, a)
		ON CONFLICT (room_type_id, day) DO UPDATE SET available = EXCLUDED.available, updated_at = now()`,
		roomTypeID, dates, available)
	if err != nil {
		return fmt.Errorf("gravando retrato de disponibilidade: %w", err)
	}
	return nil
}

// SoldOutDays lista as datas em [from, to) sem nenhum quarto disponível.
func (r *Repository) SoldOutDays(ctx context.Context, roomTypeID string, from, to kernel.Date) ([]kernel.Date, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT day FROM availability_snapshot
		WHERE room_type_id = $1 AND day >= $2 AND day < $3 AND available <= 0 ORDER BY day`,
		roomTypeID, from.Time(), to.Time())
	if err != nil {
		return nil, fmt.Errorf("lendo datas esgotadas: %w", err)
	}
	defer rows.Close()
	var days []kernel.Date
	for rows.Next() {
		var day time.Time
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		days = append(days, kernel.DateOf(day))
	}
	return days, rows.Err()
}

// ---- Reservas conhecidas dos canais ----

// KnownReservations lista o que já foi importado de uma conexão.
func (r *Repository) KnownReservations(ctx context.Context, connectionID string) ([]app.KnownReservation, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT external_id, COALESCE(mapping_id::text, ''), fingerprint, cancelled, check_out
		FROM external_reservations WHERE connection_id = $1`, connectionID)
	if err != nil {
		return nil, fmt.Errorf("lendo reservas conhecidas: %w", err)
	}
	defer rows.Close()
	var known []app.KnownReservation
	for rows.Next() {
		var (
			entry    app.KnownReservation
			checkOut *time.Time
		)
		if err := rows.Scan(&entry.ExternalID, &entry.MappingID, &entry.Fingerprint, &entry.Cancelled, &checkOut); err != nil {
			return nil, err
		}
		if checkOut != nil {
			entry.CheckOut = kernel.DateOf(*checkOut)
		}
		known = append(known, entry)
	}
	return known, rows.Err()
}

// SaveKnownReservation grava o estado conhecido de uma reserva do canal.
func (r *Repository) SaveKnownReservation(ctx context.Context, connectionID string, known app.KnownReservation) error {
	var (
		mappingID *string
		checkOut  *time.Time
	)
	if known.MappingID != "" {
		mappingID = &known.MappingID
	}
	if !known.CheckOut.IsZero() {
		t := known.CheckOut.Time()
		checkOut = &t
	}
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO external_reservations (connection_id, external_id, mapping_id, fingerprint, cancelled, check_out, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (connection_id, external_id) DO UPDATE SET
			mapping_id = COALESCE(EXCLUDED.mapping_id, external_reservations.mapping_id),
			fingerprint = EXCLUDED.fingerprint, cancelled = EXCLUDED.cancelled,
			check_out = COALESCE(EXCLUDED.check_out, external_reservations.check_out), updated_at = now()`,
		connectionID, known.ExternalID, mappingID, known.Fingerprint, known.Cancelled, checkOut)
	if err != nil {
		return fmt.Errorf("gravando reserva conhecida: %w", err)
	}
	return nil
}

// ---- Log de sincronização ----

// AddSyncLog grava um registro de sincronização.
func (r *Repository) AddSyncLog(ctx context.Context, log domain.SyncLog) error {
	_, err := r.tx.DB(ctx).Exec(ctx, `
		INSERT INTO sync_log (id, connection_id, direction, operation, success, detail, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		log.ID, log.ConnectionID, log.Direction, log.Operation, log.Success, log.Detail, log.CreatedAt)
	return err
}

// SyncLogs devolve os registros mais recentes de uma conexão.
func (r *Repository) SyncLogs(ctx context.Context, connectionID string, limit int) ([]domain.SyncLog, error) {
	rows, err := r.tx.DB(ctx).Query(ctx, `
		SELECT id, connection_id, direction, operation, success, detail, created_at
		FROM sync_log WHERE connection_id = $1 ORDER BY created_at DESC LIMIT $2`, connectionID, limit)
	if err != nil {
		return nil, fmt.Errorf("lendo log de sincronização: %w", err)
	}
	defer rows.Close()
	var logs []domain.SyncLog
	for rows.Next() {
		var log domain.SyncLog
		if err := rows.Scan(&log.ID, &log.ConnectionID, &log.Direction, &log.Operation, &log.Success, &log.Detail, &log.CreatedAt); err != nil {
			return nil, err
		}
		logs = append(logs, log)
	}
	return logs, rows.Err()
}

// TryPullLock tenta obter a trava de busca de reservas. É um "advisory lock"
// transacional: liberado sozinho no COMMIT/ROLLBACK.
func (r *Repository) TryPullLock(ctx context.Context) (bool, error) {
	var locked bool
	err := r.tx.DB(ctx).QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, pullLockKey).Scan(&locked)
	return locked, err
}
