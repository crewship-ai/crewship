package componentcatalog

import (
	"fmt"
	"math"
	"sort"

	"github.com/crewship-ai/crewship/internal/modelcatalog"
)

// ValidatePrices checks every rate card of a price catalog: finite,
// non-negative USD-per-million rates on every channel, and context tiers on
// a positive, strictly increasing threshold. It returns every problem found,
// sorted, so a publishing check can show them all at once.
//
// The shipped snapshot must pass it (see the tests). At runtime a price
// consumer that meets a rate it cannot use already falls back to its ceiling,
// so this is a gate for catalogs, not a second runtime check.
func ValidatePrices(c modelcatalog.Catalog) []string {
	var problems []string
	for _, provider := range c.Providers() {
		for _, m := range c.Models(provider) {
			if m.Cost == nil {
				continue
			}
			key := provider + "/" + m.ID
			check := func(where, channel string, v float64) {
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
					problems = append(problems, fmt.Sprintf("%s: %s %s rate %v is not a finite non-negative number", key, where, channel, v))
				}
			}
			checkRates := func(where string, in, out float64, cacheRead, cacheWrite *float64) {
				check(where, "input", in)
				check(where, "output", out)
				if cacheRead != nil {
					check(where, "cache_read", *cacheRead)
				}
				if cacheWrite != nil {
					check(where, "cache_write", *cacheWrite)
				}
			}
			checkRates("base", m.Cost.Input, m.Cost.Output, m.Cost.CacheRead, m.Cost.CacheWrite)
			var last int64
			for i, t := range m.Cost.Tiers {
				where := fmt.Sprintf("tier %d", i)
				if t.Tier.Type != "context" || t.Tier.Size <= last {
					problems = append(problems, fmt.Sprintf("%s: %s threshold %s/%d is not a context size above %d", key, where, t.Tier.Type, t.Tier.Size, last))
				}
				last = t.Tier.Size
				checkRates(where, t.Input, t.Output, t.CacheRead, t.CacheWrite)
			}
		}
	}
	sort.Strings(problems)
	return problems
}
