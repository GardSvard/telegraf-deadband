# telegraf-deadband

An external [Telegraf](https://github.com/influxdata/telegraf) **processor** plugin
that drops writes for metrics that aren't changing, while still writing at a
steady minimum rate. It runs as a standalone binary via `processors.execd`, so
you don't need to fork or rebuild Telegraf.

## What it does

You configure a list of **rules**. Each rule picks some metrics (by measurement
name and/or tags) and sets its own write cadence and change threshold. The
**first matching rule** wins; metrics that match no rule pass through untouched
(never dropped, never delayed).

For each series (measurement name + tags) a rule covers, the plugin remembers
the last value it wrote and when. It writes the next metric when:

1. it is the first one for that series, or
2. `max_interval` has passed since the last write — a **heartbeat**, so you still
   get periodic points when nothing changes, or
3. `min_interval` has passed **and** a numeric field has moved by more than
   `delta` since the last write.

Anything else is dropped. With `min_interval = 1s` and `max_interval = 3m` you
get **at most one write per second** and **at least one every three minutes** per
series.

The change is measured against the last *written* value, not the last value
seen, so a slow drift in tiny steps still gets written once it adds up past
`delta`. String and boolean fields are ignored when deciding what changed.

## Input format

This is an `execd` processor: Telegraf sends each metric as **InfluxDB line
protocol** on stdin (`data_format = "influx"`), and the shim parses it back into
a metric with four parts:

```
modbus,device=boiler_1,register=temperature value=21.5 1700000000000000000
└name┘ └────────── tags ──────────────────┘ └ field ─┘ └ timestamp (ns) ─┘
```

| Part      | Example                              | Used for |
|-----------|--------------------------------------|----------|
| name      | `modbus`                             | rule `name` selector |
| tags      | `device=boiler_1, register=temperature` | rule `tags` selectors (picks the rule) |
| field     | `value=21.5`                         | the number `delta` is measured against |
| timestamp | nanoseconds                          | the `min_interval` / `max_interval` clock |

**Tags and field values are different things.** Tags such as
`register=temperature` say *which* point this is; the reading itself is a
**field**. The plugin uses tags only to choose a rule, then compares that rule's
`delta` against the metric's numeric **field(s)**. So the tag decides *which*
threshold applies, and the field value is what the threshold measures.

### Field names don't have to be `value`

The field can be called anything — the plugin checks every numeric field
whatever its name. `value` above is just an example; the Modbus input often names
fields after the register (`temperature`, `reg_40001`, …). The default `delta`
applies to all of them automatically.

Field names matter only for `field_delta`, which sets a different threshold per
field. **Its keys must match the field names your Modbus config actually
produces** — use `value` only if that is literally the field name. A key that
matches no field is ignored, and that field falls back to the default `delta`.

If a metric has several numeric fields, it is written when **any** one of them
moves past its threshold.

### Value datatypes

The deadband applies to every numeric field type; strings and bools are ignored:

| Line protocol | Parsed as | Deadband |
|---------------|-----------|----------|
| `temperature=21.5` | float64 | measured against `delta` |
| `temperature=21i`  | int64   | measured against `delta` |
| `temperature=21u`  | uint64  | measured against `delta` |
| `ok=true`          | bool    | ignored |
| `state="run"`      | string  | ignored |

Telegraf's Modbus data types (`INT16`, `UINT16`, `INT32`, `FLOAT32`, …) all
arrive as one of the numeric types above, so they are all handled.

## Configuration

The plugin's own config (`deadband.conf`) is a list of rules. A clean,
comment-free version lives in [`deadband.conf`](./deadband.conf); the annotated
walkthrough below is tuned for Modbus data, where every metric is named `modbus`
and registers are distinguished by a `register` tag:

```toml
[[processors.deadband]]
  ## Several "slow" registers share one tight 0.5-unit deadband. A tag maps to a
  ## LIST of patterns; the tag must match at least one of them.
  ## NOTE: scalar keys (name, *_interval, delta) MUST come before the
  ## [...tags] / [...field_delta] sub-tables, or TOML nests them inside.
  [[processors.deadband.rule]]
    name = "modbus"            # measurement name; glob-capable; empty = any
    min_interval = "1s"
    max_interval = "3m"
    delta = 0.5
    [processors.deadband.rule.tags]
      register = ["temperature", "humidity", "flow_*"]

  ## Pressure registers: coarser 10-unit deadband. The glob "pressure_*" plus
  ## the exact "pressure" cover both naming styles.
  [[processors.deadband.rule]]
    name = "modbus"
    min_interval = "1s"
    max_interval = "3m"
    delta = 10.0
    [processors.deadband.rule.tags]
      register = ["pressure", "pressure_*"]

  ## Catch-all for any other modbus register: keep at most 1/min unless it
  ## moves by 1.0. Leave this out entirely to let unmatched registers pass
  ## through untouched.
  [[processors.deadband.rule]]
    name = "modbus"
    min_interval = "1s"
    max_interval = "1m"
    delta = 1.0
```

Each rule supports:

| Option        | Type                | Default | Meaning |
|---------------|---------------------|---------|---------|
| `name`        | string (glob)       | any     | Measurement name to match. Empty matches any name. |
| `tags`        | map<string,[]glob>  | any     | Per-tag list of patterns; the tag must match one. Multiple tags are ANDed. |
| `min_interval`| duration            | `1s`    | Minimum gap between writes of a series (rate limit). |
| `max_interval`| duration            | `3m`    | Maximum gap between writes of a series (heartbeat). |
| `delta`       | float               | `0`     | Default absolute change threshold per numeric field. |
| `field_delta` | map<string,float>   | empty   | Per-field overrides for `delta`. |

### Matching multiple values

Each tag selector is a **list** of patterns; the tag matches if it equals **any**
entry. Patterns use Telegraf's glob syntax:

```toml
[processors.deadband.rule.tags]
  register = ["temperature", "humidity", "flow_*"]   # 2 exact + 1 glob
```

- Plain strings match exactly: `"temperature"`.
- `*`, `?`, and `[...]` turn on globbing: `"flow_*"`, `"reg_??"`, `"reg_[0-9]"`.
- To match several values, list them as separate elements (`["a", "b"]`). A comma
  string (`"a,b"`) does **not** work — it matches the literal text `a,b`.
- Braces (`{a,b}`) only work next to a wildcard (`"{temp,flow}_*"`); alone they
  are literal. Prefer the list form.

Listing several tags in one rule **ANDs** them — all must match. Rules run top to
bottom, so put specific rules first and any catch-all last.

## Build

```sh
go build -o telegraf-deadband ./cmd/telegraf-deadband
```

## Run inside Telegraf

Wire the binary into your Telegraf config with `processors.execd`:

```toml
[[processors.execd]]
  command = ["/path/to/telegraf-deadband", "-config", "/path/to/deadband.conf"]
  data_format = "influx"
```

See [`plugin.conf`](./plugin.conf) for a complete example.

## Test it by hand

The binary reads influx line protocol on stdin and writes the kept metrics to
stdout:

```sh
printf '%s\n' \
  'modbus,register=temperature v=10 0' \
  'modbus,register=temperature v=10.4 500000000' \
  'modbus,register=temperature v=10.5 2000000000' \
  'modbus,register=temperature v=20 4000000000' \
  'modbus,register=pressure v=999 4000000000' \
  | ./telegraf-deadband -config deadband.conf -poll_interval_disabled
```

With a temperature rule of `delta = 1.0`, only the first temperature reading and
the `v=20` jump survive — the `+0.4` is rate-limited and the `+0.1` is below
delta. The `pressure` metric matches no rule, so it passes straight through.

## Notes / limitations

- Timing uses each metric's own timestamp, not wall-clock time, so the plugin
  behaves deterministically with batched or replayed data.
- Metrics that arrive *older* than the last write for their series (out of order)
  are passed through without moving the baseline.
- Per-series state is held in memory and is not currently expired, so very
  high-cardinality streams will grow the state map over time.

## Tests

```sh
go test ./...
```
