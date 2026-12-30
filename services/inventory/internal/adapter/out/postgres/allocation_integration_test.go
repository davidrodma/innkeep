//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/davidrodma/innkeep/pkg/kernel"
	"github.com/davidrodma/innkeep/pkg/platform/postgres/pgtest"
	inventorypg "github.com/davidrodma/innkeep/services/inventory/internal/adapter/out/postgres"
	"github.com/davidrodma/innkeep/services/inventory/internal/domain"
	"github.com/davidrodma/innkeep/services/inventory/migrations"
)

// TestExclusionConstraintPreventsDoubleBooking dispara 20 gravações
// simultâneas do MESMO quarto em datas sobrepostas. A restrição EXCLUDE do
// PostgreSQL deve deixar passar exatamente uma — sem nenhum lock na aplicação.
func TestExclusionConstraintPreventsDoubleBooking(t *testing.T) {
	tx := pgtest.FreshDatabase(t, migrations.FS)
	ctx := context.Background()
	catalog := inventorypg.NewCatalogRepository(tx)
	allocations := inventorypg.NewAllocationRepository(tx)

	propertyID, roomTypeID, roomID := kernel.NewID(), kernel.NewID(), kernel.NewID()
	if _, err := catalog.UpsertRoomType(ctx, domain.RoomType{ID: roomTypeID, PropertyID: propertyID, Name: "Suíte", MaxOccupancy: 2, BasePriceCents: 10000, Currency: "BRL", Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.UpsertRoom(ctx, domain.Room{ID: roomID, PropertyID: propertyID, RoomTypeID: roomTypeID, Name: "101", Active: true}); err != nil {
		t.Fatal(err)
	}

	allocation := func(stay kernel.StayPeriod) domain.Allocation {
		return domain.Allocation{
			ID: kernel.NewID(), PropertyID: propertyID, RoomTypeID: roomTypeID, RoomID: roomID,
			ReservationID: kernel.NewID(), Kind: domain.AllocationReservation, Stay: stay, CreatedAt: time.Now(),
		}
	}

	const attempts = 20
	var (
		wg               sync.WaitGroup
		mu               sync.Mutex
		succeeded, taken int
	)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Períodos diferentes, mas todos disputam a noite do dia 21.
			err := allocations.Insert(ctx, allocation(kernel.MustStayPeriod(fmt.Sprintf("2026-11-%02d", 20+i%2), "2026-11-23")))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, domain.ErrRoomTaken):
				taken++
			default:
				t.Errorf("erro inesperado: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if succeeded != 1 || taken != attempts-1 {
		t.Fatalf("esperado 1 sucesso e %d recusas; obtido %d e %d", attempts-1, succeeded, taken)
	}

	// Intervalo semiaberto: quem entra no dia 23 não conflita com quem sai no dia 23.
	if err := allocations.Insert(ctx, allocation(kernel.MustStayPeriod("2026-11-23", "2026-11-25"))); err != nil {
		t.Fatalf("entrada no dia da saída deveria ser permitida: %v", err)
	}

	// O quarto aparece como ocupado na busca de quartos livres.
	free, err := allocations.FreeRooms(ctx, roomTypeID, kernel.MustStayPeriod("2026-11-21", "2026-11-22"), "")
	if err != nil || len(free) != 0 {
		t.Fatalf("o quarto não deveria estar livre: %v %v", free, err)
	}
}
