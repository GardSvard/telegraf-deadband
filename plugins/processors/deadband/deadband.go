//go:generate ../../../tools/readme_config_includer/generator
package deadband

import (
	_ "embed"
	"fmt"
	"sync"
	"time"

	"github.com/influxdata/telegraf"
	"github.com/influxdata/telegraf/config"
	"github.com/influxdata/telegraf/filter"
	"github.com/influxdata/telegraf/plugins/processors"
)

//go:embed sample.conf
var sampleConfig string

// Deadband suppresses metrics that have not changed meaningfully, while still
// guaranteeing a minimum and maximum write cadence per series.
//
// Behaviour is configured as a list of rules. Each rule selects metrics by
// measurement name and/or tags and carries its own min_interval, max_interval
// and delta thresholds. For a given metric the first matching rule applies; a
// metric that matches no rule is passed through unchanged.
//
// For every series (metric name + tag set) the plugin keeps the last *written*
// value of each numeric field and the time it was written. A metric covered by
// a rule is kept when:
//
//   - it is the first time we see the series, or
//   - at least MaxInterval has elapsed since the last write (heartbeat), or
//   - at least MinInterval has elapsed AND some numeric field deviates from the
//     last written value by more than its delta threshold.
//
// Otherwise the metric is dropped. Non-numeric fields (strings/bools) are
// ignored for the deadband decision.
type Deadband struct {
	Rules []*Rule `toml:"rule"`

	Log telegraf.Logger `toml:"-"`

	mu     sync.Mutex
	states map[uint64]*seriesState
}

// Rule selects a set of metrics and the cadence/threshold applied to them.
type Rule struct {
	// Name selects by measurement name. Supports glob patterns
	// (e.g. "modbus", "modbus*"). Empty matches any name.
	Name string `toml:"name"`

	// Tags selects by tag value. Every entry must match: the metric must carry
	// the tag and its value must match at least one of the (glob-capable)
	// patterns listed for that tag. Tags not listed here are ignored. Empty
	// matches any tags.
	Tags map[string][]string `toml:"tags"`

	// MinInterval is the shortest time allowed between two writes of the same
	// series (rate limit). Default 1s.
	MinInterval config.Duration `toml:"min_interval"`

	// MaxInterval is the longest time allowed between two writes of the same
	// series (heartbeat). Default 3m.
	MaxInterval config.Duration `toml:"max_interval"`

	// Delta is the default absolute threshold applied to every numeric field.
	// 0 means "write on any change".
	Delta float64 `toml:"delta"`

	// FieldDelta holds per-field-name overrides for Delta.
	FieldDelta map[string]float64 `toml:"field_delta"`

	nameFilter filter.Filter
	tagFilters map[string]filter.Filter
}

type seriesState struct {
	lastWrite time.Time
	values    map[string]float64
}

func (*Deadband) SampleConfig() string {
	return sampleConfig
}

func (d *Deadband) Init() error {
	for i, r := range d.Rules {
		if r.MinInterval <= 0 {
			r.MinInterval = config.Duration(time.Second)
		}
		if r.MaxInterval <= 0 {
			r.MaxInterval = config.Duration(3 * time.Minute)
		}
		if time.Duration(r.MinInterval) > time.Duration(r.MaxInterval) {
			return fmt.Errorf("rule %d: min_interval (%s) must not exceed max_interval (%s)",
				i, time.Duration(r.MinInterval), time.Duration(r.MaxInterval))
		}
		if r.Delta < 0 {
			return fmt.Errorf("rule %d: delta must be >= 0, got %v", i, r.Delta)
		}
		for name, v := range r.FieldDelta {
			if v < 0 {
				return fmt.Errorf("rule %d: field_delta[%q] must be >= 0, got %v", i, name, v)
			}
		}

		if r.Name != "" {
			f, err := filter.Compile([]string{r.Name})
			if err != nil {
				return fmt.Errorf("rule %d: invalid name pattern %q: %w", i, r.Name, err)
			}
			r.nameFilter = f
		}
		if len(r.Tags) > 0 {
			r.tagFilters = make(map[string]filter.Filter, len(r.Tags))
			for k, patterns := range r.Tags {
				if len(patterns) == 0 {
					return fmt.Errorf("rule %d: tag %q has no patterns", i, k)
				}
				f, err := filter.Compile(patterns)
				if err != nil {
					return fmt.Errorf("rule %d: invalid tag pattern %q=%v: %w", i, k, patterns, err)
				}
				r.tagFilters[k] = f
			}
		}
	}
	d.states = make(map[uint64]*seriesState)
	return nil
}

func (d *Deadband) Apply(in ...telegraf.Metric) []telegraf.Metric {
	d.mu.Lock()
	defer d.mu.Unlock()

	out := in[:0] // reuse the backing array; we only ever keep a subset
	for _, m := range in {
		rule := d.match(m)
		if rule == nil {
			// No rule covers this metric: pass it through untouched.
			out = append(out, m)
			continue
		}
		if d.keep(rule, m) {
			out = append(out, m)
		} else {
			m.Drop()
		}
	}
	return out
}

// match returns the first rule that selects m, or nil if none do.
func (d *Deadband) match(m telegraf.Metric) *Rule {
	for _, r := range d.Rules {
		if r.matches(m) {
			return r
		}
	}
	return nil
}

func (r *Rule) matches(m telegraf.Metric) bool {
	if r.nameFilter != nil && !r.nameFilter.Match(m.Name()) {
		return false
	}
	for k, f := range r.tagFilters {
		v, ok := m.GetTag(k)
		if !ok || !f.Match(v) {
			return false
		}
	}
	return true
}

// keep decides whether to write m under the given rule and updates the
// per-series state accordingly.
func (d *Deadband) keep(r *Rule, m telegraf.Metric) bool {
	id := m.HashID()
	t := m.Time()

	st, ok := d.states[id]
	if !ok {
		// First time we have ever seen this series: always write.
		d.record(id, t, m)
		return true
	}

	elapsed := t.Sub(st.lastWrite)

	switch {
	case elapsed < 0:
		// Out-of-order / replayed metric older than our last write. Pass it
		// through but do not move the baseline, so we don't corrupt the
		// cadence for in-order data.
		return true
	case elapsed >= time.Duration(r.MaxInterval):
		// Heartbeat: force a write even if nothing changed.
		d.record(id, t, m)
		return true
	case elapsed < time.Duration(r.MinInterval):
		// Rate limit: too soon since the last write.
		return false
	default:
		if exceedsDelta(r, st, m) {
			d.record(id, t, m)
			return true
		}
		return false
	}
}

// exceedsDelta reports whether any numeric field of m deviates from the last
// written value by more than that field's delta threshold. A field we have not
// seen before counts as a change.
func exceedsDelta(r *Rule, st *seriesState, m telegraf.Metric) bool {
	for _, f := range m.FieldList() {
		cur, ok := toFloat(f.Value)
		if !ok {
			continue // ignore non-numeric fields
		}
		prev, seen := st.values[f.Key]
		if !seen {
			return true // new numeric field
		}
		if abs(cur-prev) > r.deltaFor(f.Key) {
			return true
		}
	}
	return false
}

func (r *Rule) deltaFor(field string) float64 {
	if v, ok := r.FieldDelta[field]; ok {
		return v
	}
	return r.Delta
}

// record marks the metric as written: stores its timestamp and merges its
// numeric fields into the series baseline.
func (d *Deadband) record(id uint64, t time.Time, m telegraf.Metric) {
	st := d.states[id]
	if st == nil {
		st = &seriesState{values: make(map[string]float64)}
		d.states[id] = st
	}
	st.lastWrite = t
	for _, f := range m.FieldList() {
		if v, ok := toFloat(f.Value); ok {
			st.values[f.Key] = v
		}
	}
}

func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case int16:
		return float64(n), true
	case int8:
		return float64(n), true
	case int:
		return float64(n), true
	case uint64:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint:
		return float64(n), true
	default:
		// bool, string, []byte and anything else are non-numeric.
		return 0, false
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func init() {
	processors.Add("deadband", func() telegraf.Processor {
		return &Deadband{}
	})
}
