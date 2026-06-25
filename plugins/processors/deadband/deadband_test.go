package deadband

import (
	"testing"
	"time"

	"github.com/influxdata/telegraf"
	"github.com/influxdata/telegraf/config"
	"github.com/influxdata/telegraf/metric"
)

func newProc(t *testing.T, rules ...*Rule) *Deadband {
	t.Helper()
	d := &Deadband{Rules: rules}
	if err := d.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return d
}

// modbusRule builds a rule covering measurement "modbus" with the given delta.
// tags maps each tag key to one-or-more glob patterns (any of which may match).
func modbusRule(delta float64, tags map[string][]string) *Rule {
	return &Rule{
		Name:        "modbus",
		Tags:        tags,
		MinInterval: config.Duration(time.Second),
		MaxInterval: config.Duration(3 * time.Minute),
		Delta:       delta,
	}
}

// sel is a shorthand for a single-tag selector with one or more patterns.
func sel(key string, patterns ...string) map[string][]string {
	return map[string][]string{key: patterns}
}

func mk(name string, tags map[string]string, fields map[string]interface{}, tm time.Time) telegraf.Metric {
	return metric.New(name, tags, fields, tm)
}

// apply pushes one metric and reports whether it was kept (written).
func apply(d *Deadband, m telegraf.Metric) bool {
	return len(d.Apply(m)) == 1
}

func TestUnmatchedMetricPassesThrough(t *testing.T) {
	d := newProc(t, modbusRule(1.0, sel("register", "temperature")))
	base := time.Unix(0, 0)

	// Wrong measurement name: no rule matches -> always kept, no rate limiting.
	if !apply(d, mk("cpu", nil, map[string]interface{}{"v": 1.0}, base)) {
		t.Fatal("unmatched measurement should pass through")
	}
	if !apply(d, mk("cpu", nil, map[string]interface{}{"v": 1.0}, base.Add(time.Millisecond))) {
		t.Fatal("unmatched measurement should not be rate limited")
	}

	// Right name but tag doesn't match the rule selector: also passes through.
	tags := map[string]string{"register": "pressure"}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 1.0}, base)) {
		t.Fatal("modbus with non-selected tag should pass through")
	}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 1.0}, base.Add(time.Millisecond))) {
		t.Fatal("non-selected tag should not be rate limited")
	}
}

func TestFirstMatchedMetricKept(t *testing.T) {
	d := newProc(t, modbusRule(1.0, sel("register", "temperature")))
	m := mk("modbus", map[string]string{"register": "temperature"}, map[string]interface{}{"v": 1.0}, time.Unix(0, 0))
	if !apply(d, m) {
		t.Fatal("first matched metric should be kept")
	}
}

func TestRateLimitDropsWithinMinInterval(t *testing.T) {
	tags := map[string]string{"register": "temperature"}
	d := newProc(t, modbusRule(0, sel("register", "temperature"))) // delta 0: any change would normally write
	base := time.Unix(100, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"v": 1.0}, base))

	if apply(d, mk("modbus", tags, map[string]interface{}{"v": 99.0}, base.Add(500*time.Millisecond))) {
		t.Fatal("metric within min_interval should be dropped")
	}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 99.0}, base.Add(time.Second))) {
		t.Fatal("metric at min_interval with change should be kept")
	}
}

func TestDeltaSuppressesSmallChanges(t *testing.T) {
	tags := map[string]string{"register": "temperature"}
	d := newProc(t, modbusRule(1.0, sel("register", "temperature")))
	base := time.Unix(200, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"v": 10.0}, base))

	if apply(d, mk("modbus", tags, map[string]interface{}{"v": 10.5}, base.Add(2*time.Second))) {
		t.Fatal("sub-delta change should be dropped")
	}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 11.5}, base.Add(4*time.Second))) {
		t.Fatal("supra-delta change should be kept")
	}
}

func TestBaselineIsLastWrittenNotLastSeen(t *testing.T) {
	tags := map[string]string{"register": "temperature"}
	d := newProc(t, modbusRule(1.0, sel("register", "temperature")))
	base := time.Unix(300, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"v": 0.0}, base))

	if apply(d, mk("modbus", tags, map[string]interface{}{"v": 0.6}, base.Add(2*time.Second))) {
		t.Fatal("0.6 vs baseline 0.0 should be dropped")
	}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 1.2}, base.Add(4*time.Second))) {
		t.Fatal("1.2 vs baseline 0.0 should be kept")
	}
}

func TestHeartbeatWritesUnchanged(t *testing.T) {
	tags := map[string]string{"register": "temperature"}
	d := newProc(t, modbusRule(1.0, sel("register", "temperature")))
	base := time.Unix(400, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"v": 5.0}, base))

	if apply(d, mk("modbus", tags, map[string]interface{}{"v": 5.0}, base.Add(2*time.Second))) {
		t.Fatal("unchanged within max_interval should be dropped")
	}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 5.0}, base.Add(3*time.Minute))) {
		t.Fatal("unchanged at max_interval should be kept (heartbeat)")
	}
}

func TestFirstMatchingRuleWins(t *testing.T) {
	// A specific rule for temperature (delta 0.5) precedes a catch-all modbus
	// rule (delta 100). Temperature metrics must use the specific rule.
	specific := modbusRule(0.5, sel("register", "temperature"))
	catchall := modbusRule(100.0, nil)
	d := newProc(t, specific, catchall)

	tags := map[string]string{"register": "temperature"}
	base := time.Unix(500, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"v": 20.0}, base))

	// +0.8 exceeds the specific 0.5 delta (but not the catch-all 100): kept.
	if !apply(d, mk("modbus", tags, map[string]interface{}{"v": 20.8}, base.Add(2*time.Second))) {
		t.Fatal("temperature should be governed by the specific rule")
	}

	// A different register falls through to the catch-all rule (delta 100).
	other := map[string]string{"register": "pressure"}
	apply(d, mk("modbus", other, map[string]interface{}{"v": 1000.0}, base))
	if apply(d, mk("modbus", other, map[string]interface{}{"v": 1050.0}, base.Add(2*time.Second))) {
		t.Fatal("pressure +50 is below the catch-all delta 100 -> dropped")
	}
}

func TestGlobTagMatch(t *testing.T) {
	d := newProc(t, modbusRule(1.0, sel("register", "temp_*")))
	base := time.Unix(600, 0)
	tags := map[string]string{"register": "temp_inlet"}

	apply(d, mk("modbus", tags, map[string]interface{}{"v": 10.0}, base))
	// Sub-delta change is dropped, proving the glob rule actually matched.
	if apply(d, mk("modbus", tags, map[string]interface{}{"v": 10.2}, base.Add(2*time.Second))) {
		t.Fatal("glob-matched register should be governed by the rule")
	}
}

func TestMultiValueTagSelector(t *testing.T) {
	// One rule (delta 1.0) covers several registers via a list of values, plus
	// a glob. Each listed register is governed; an unlisted one passes through.
	d := newProc(t, modbusRule(1.0, sel("register", "temperature", "humidity", "flow_*")))
	base := time.Unix(900, 0)

	for _, reg := range []string{"temperature", "humidity", "flow_inlet"} {
		tags := map[string]string{"register": reg}
		apply(d, mk("modbus", tags, map[string]interface{}{"v": 10.0}, base))
		// Sub-delta change is dropped -> proves the rule matched this register.
		if apply(d, mk("modbus", tags, map[string]interface{}{"v": 10.2}, base.Add(2*time.Second))) {
			t.Fatalf("register %q should be governed by the rule", reg)
		}
	}

	// A register not in the list and not matching the glob: passes through.
	other := map[string]string{"register": "pressure"}
	apply(d, mk("modbus", other, map[string]interface{}{"v": 10.0}, base))
	if !apply(d, mk("modbus", other, map[string]interface{}{"v": 10.2}, base.Add(time.Millisecond))) {
		t.Fatal("unlisted register should pass through untouched")
	}
}

func TestPerFieldDeltaOverride(t *testing.T) {
	r := modbusRule(0.5, sel("register", "combo"))
	r.FieldDelta = map[string]float64{"pressure": 10.0}
	d := newProc(t, r)

	tags := map[string]string{"register": "combo"}
	base := time.Unix(700, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"temp": 20.0, "pressure": 1000.0}, base))

	if apply(d, mk("modbus", tags, map[string]interface{}{"temp": 20.2, "pressure": 1005.0}, base.Add(2*time.Second))) {
		t.Fatal("all fields sub-delta should be dropped")
	}
	if !apply(d, mk("modbus", tags, map[string]interface{}{"temp": 20.8, "pressure": 1005.0}, base.Add(4*time.Second))) {
		t.Fatal("temp supra-delta should be kept")
	}
}

func TestNonNumericIgnored(t *testing.T) {
	tags := map[string]string{"register": "temperature"}
	d := newProc(t, modbusRule(1.0, sel("register", "temperature")))
	base := time.Unix(800, 0)
	apply(d, mk("modbus", tags, map[string]interface{}{"msg": "hello", "code": 200}, base))

	if apply(d, mk("modbus", tags, map[string]interface{}{"msg": "world", "code": 200}, base.Add(2*time.Second))) {
		t.Fatal("string-only change should be dropped (non-numeric ignored)")
	}
}

func TestInitValidation(t *testing.T) {
	if err := (&Deadband{Rules: []*Rule{{
		MinInterval: config.Duration(5 * time.Minute),
		MaxInterval: config.Duration(time.Minute),
	}}}).Init(); err == nil {
		t.Fatal("expected error when min_interval > max_interval")
	}
	if err := (&Deadband{Rules: []*Rule{{Delta: -1}}}).Init(); err == nil {
		t.Fatal("expected error for negative delta")
	}
}
