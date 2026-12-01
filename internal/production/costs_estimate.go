package production

import "context"

// CostEstimator snapshots the current equivalent-cost rates and returns a
// pricing function for callers that aggregate their own dimensions (for
// example the P0-3 cost-attribution report). The rates are read once, so
// pricing many rows does not hit the settings store repeatedly.
func (s *Service) CostEstimator(ctx context.Context) (func(model string, input, output, cacheCreation, cacheRead int64) (float64, bool), error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	rates := settings.CostRates
	return func(model string, input, output, cacheCreation, cacheRead int64) (float64, bool) {
		rate, ok := lookupRate(rates, model)
		if !ok {
			return 0, false
		}
		cost := float64(input)*rate.Input/1e6 +
			float64(output)*rate.Output/1e6 +
			float64(cacheCreation)*rate.CacheWrite/1e6 +
			float64(cacheRead)*rate.CacheRead/1e6
		return cost, true
	}, nil
}
