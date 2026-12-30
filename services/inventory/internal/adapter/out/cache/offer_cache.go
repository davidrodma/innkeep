// Package cache contém o adaptador de saída do inventário para o Redis.
package cache

import (
	"context"
	"log/slog"
	"time"

	"github.com/davidrodma/innkeep/pkg/platform/redisx"
	"github.com/davidrodma/innkeep/services/inventory/internal/domain"
)

// offerTTL é a validade máxima de uma busca em cache. Mesmo que uma
// invalidação se perca (Redis reiniciado, por exemplo), o dado velho some
// sozinho em pouco tempo. A reserva em si nunca depende do cache: quem decide
// se há quarto é o banco, na hora de alocar.
const offerTTL = 60 * time.Second

// OfferCache implementa app.OfferCache sobre o cache-aside de redisx.
type OfferCache struct {
	cache *redisx.Cache
}

// NewOfferCache cria o cache de buscas de disponibilidade.
func NewOfferCache(cache *redisx.Cache) *OfferCache { return &OfferCache{cache: cache} }

// Offers devolve a busca em cache ou a calcula com load.
func (c *OfferCache) Offers(ctx context.Context, propertyID, key string, load func(ctx context.Context) ([]domain.Offer, error)) ([]domain.Offer, error) {
	return redisx.GetOrLoad(ctx, c.cache, propertyID, key, offerTTL, load)
}

// Invalidate descarta todas as buscas em cache de uma propriedade.
func (c *OfferCache) Invalidate(ctx context.Context, propertyID string) {
	if err := c.cache.Invalidate(ctx, propertyID); err != nil {
		slog.WarnContext(ctx, "falha ao invalidar cache de disponibilidade", slog.Any("erro", err))
	}
}
