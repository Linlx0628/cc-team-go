package app

import (
	"context"

	"cc-team-go/internal/gateway"
	"cc-team-go/internal/production"
)

// productionObserver adapts production.Service to gateway.ProductionObserver.
type productionObserver struct{ svc *production.Service }

func (o productionObserver) Enabled(ctx context.Context) bool { return o.svc.Enabled(ctx) }

func (o productionObserver) ObserveBody(ctx context.Context, meta gateway.ProductionMeta, protocol string, body []byte) (int, error) {
	return o.svc.ObserveBody(ctx, production.IngestMeta{
		UserKey:  meta.UserKey,
		UserName: meta.UserName,
		Profile:  meta.Profile,
		Session:  meta.Session,
		Model:    meta.Model,
	}, protocol, body)
}
