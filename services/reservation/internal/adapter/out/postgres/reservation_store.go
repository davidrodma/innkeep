// Package postgres contém os adaptadores de saída do serviço de reservas para
// o PostgreSQL: o repositório event-sourced, o modelo de leitura e as
// políticas das propriedades.
package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/eventstore"
	"github.com/davidrodma/innkeep/pkg/platform/messaging"
	"github.com/davidrodma/innkeep/pkg/platform/postgres"
	"github.com/davidrodma/innkeep/services/reservation/internal/app/port"
	"github.com/davidrodma/innkeep/services/reservation/internal/domain"
)

const aggregateType = "reservation"

// ReservationStore implementa port.ReservationStore sobre o Event Store.
//
// Repare no que este repositório NÃO tem: UPDATE. "Salvar" uma reserva é
// acrescentar eventos; "carregar" é ler os eventos e reaplicá-los.
type ReservationStore struct {
	tx     *postgres.TxManager
	events *eventstore.Store
}

// NewReservationStore cria o repositório.
func NewReservationStore(tx *postgres.TxManager) *ReservationStore {
	return &ReservationStore{tx: tx, events: eventstore.New(tx)}
}

// Load lê o fluxo de eventos do agregado e reconstrói o estado atual.
//
// Não há snapshots: uma reserva acumula poucas dezenas de eventos na vida
// inteira, e reaplicá-los custa microssegundos. Snapshots só compensam em
// agregados com milhares de eventos (uma conta-corrente, por exemplo).
func (s *ReservationStore) Load(ctx context.Context, id string) (*domain.Reservation, error) {
	stored, err := s.events.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		return nil, domain.ErrNotFound
	}
	history := make([]domain.Event, 0, len(stored))
	for _, record := range stored {
		event, err := domain.DecodeEvent(record.Type, record.Payload)
		if err != nil {
			return nil, err
		}
		history = append(history, event)
	}
	return domain.FromHistory(history), nil
}

// Save acrescenta os eventos pendentes ao fluxo do agregado.
func (s *ReservationStore) Save(ctx context.Context, reservation *domain.Reservation, actor string) error {
	changes := reservation.Changes()
	if len(changes) == 0 {
		return nil
	}
	trace := messaging.MetadataFrom(ctx)
	records := make([]eventstore.Event, 0, len(changes))
	for _, change := range changes {
		payload, err := json.Marshal(change)
		if err != nil {
			return fmt.Errorf("serializando evento %s: %w", change.EventName(), err)
		}
		records = append(records, eventstore.Event{
			ID:            kernel.NewID(),
			AggregateType: aggregateType,
			AggregateID:   reservation.ID(),
			Type:          change.EventName(),
			Payload:       payload,
			Metadata: eventstore.Metadata{
				Actor: actor, CorrelationID: trace.CorrelationID, CausationID: trace.CausationID,
			},
			OccurredAt: change.OccurredAt(),
		})
	}
	if err := s.events.Append(ctx, reservation.PersistedVersion(), records); err != nil {
		return err
	}
	reservation.ClearChanges()
	return nil
}

// History devolve o fluxo de eventos em formato de linha do tempo.
func (s *ReservationStore) History(ctx context.Context, id string) ([]port.HistoryEntry, error) {
	stored, err := s.events.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		return nil, domain.ErrNotFound
	}
	entries := make([]port.HistoryEntry, 0, len(stored))
	for _, record := range stored {
		entries = append(entries, port.HistoryEntry{
			Version: record.Version, Type: record.Type, Actor: record.Metadata.Actor,
			OccurredAt: record.OccurredAt, Data: record.Payload,
		})
	}
	return entries, nil
}

// AllIDs lista os IDs de todos os agregados.
func (s *ReservationStore) AllIDs(ctx context.Context) ([]string, error) {
	rows, err := s.tx.DB(ctx).Query(ctx,
		`SELECT aggregate_id::text FROM events WHERE aggregate_type = $1 GROUP BY aggregate_id ORDER BY min(global_seq)`,
		aggregateType)
	if err != nil {
		return nil, fmt.Errorf("listando agregados: %w", err)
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
