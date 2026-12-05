// Package alarm evaluates the alarm rules of datastreams on new observations and on a clock, raises and clears
// alarms, writes the append-only alarm log and triggers notifications (URS C-01, C-05, C-07, C-10).
//
// Rule types (all per datastream):
//
//   - high, low: the value at or above (high) / at or below (low) the warning and action limits; cleared when the
//     value is back inside the limit by the hysteresis.
//
//   - low_battery: the datastream carries a battery level (%, V, …); like low.
//
//   - power_loss: the datastream carries the supply state; a value of 0 (false) means the power is lost (action);
//     any other value clears it. No limits.
//
//   - door_open: the datastream carries a door contact; a value other than 0 (true) means open (warning); 0 clears
//     it. The delay is how long the door may stay open. No limits.
//
//   - comm_loss: no new value for longer than the limits in seconds (warning, action); without limits 1.5 × the
//     datastream's expected interval (action). Checked on a clock; a new value clears it.
//
//   - sensor_fault: a value stored with quality sensor_fault (the device flagged the sensor as faulty, or the value
//     is outside the datastream's physical range; see ingest) raises it (action); the next value with another quality
//     clears it. No limits; the delay is how long the fault may last.
//
// A value with quality sensor_fault is not a reading: the value rules (high, low, low_battery, power_loss, door_open)
// skip it, so a disconnected probe reporting -127 °C raises a sensor fault, not a low-temperature alarm. It still
// proves that the device communicates (comm_loss).
//
// Delay: the condition must hold for the rule's delay before the alarm is raised (in measurement time between
// observations; a clock raises a pending alarm when no newer value ended the condition). A value back in band during
// the delay cancels it. The start of a pending delay is stored (core.alarm_pending), so a restart does not start the delay
// again: the engine takes the stored delays back when it starts and drops those whose condition ended meanwhile.
//
// At most one alarm of a rule is open: the database guarantees it (a unique index), not only the locks of a process.
package alarm

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/telemetry-digital/ctrl32-telemetry/internal/alarmmgmt"
	"github.com/telemetry-digital/ctrl32-telemetry/internal/escalate"
	"github.com/telemetry-digital/ctrl32-telemetry/internal/ingest"
	"github.com/telemetry-digital/ctrl32-telemetry/internal/metrics"
	"github.com/telemetry-digital/ctrl32-telemetry/internal/notify"
)

// Evaluated lists the rule types the engine evaluates.
var Evaluated = []string{"high", "low", "low_battery", "power_loss", "door_open", "comm_loss", "sensor_fault"}

// FaultQuality is the observation quality of a value from a faulty sensor.
const FaultQuality = "sensor_fault"

// applies reports whether a rule is evaluated on an observation.
func applies(r rule, o ingest.Observation) bool {
	switch r.Type {
	case "comm_loss", "sensor_fault":
		return true // any stored value: communication is there; its quality tells the fault
	}
	return o.Value != nil && o.Quality != FaultQuality
}

type rule struct {
	ID         string
	Type       string
	Warning    *float64
	Action     *float64
	Hysteresis float64
	Delay      time.Duration
}

// LiveSink receives alarm changes for live streams (optional).
type LiveSink interface {
	Alarm(org, alarmID, datastreamID, state, severity string, value *float64)
}

// pending is a condition waiting for its rule's delay.
type pending struct {
	since time.Time          // measurement time the condition started
	obs   ingest.Observation // the newest observation in the condition
	sev   string
	v     float64
	r     rule
}

// Engine implements ingest.Sink.
type Engine struct {
	pool  *pgxpool.Pool
	log   *slog.Logger
	notif *notify.Notifier
	Live  LiveSink
	// Escalate delivers through the rule's escalation policy; false = no policy, fall back to the global SMTP recipients.
	Escalate interface {
		OnAlarm(ctx context.Context, a escalate.Alarm) bool
	}

	mu     sync.Mutex
	rules  map[string][]rule // datastream id -> rules
	loaded map[string]time.Time
	wait   map[string]*pending // rule id -> condition waiting for the delay

	locks [64]sync.Mutex // one evaluation per rule at a time (observations and the clock)
}

// New creates the engine.
func New(pool *pgxpool.Pool, log *slog.Logger, n *notify.Notifier) *Engine {
	return &Engine{pool: pool, log: log.With("component", "alarm"), notif: n, rules: map[string][]rule{}, loaded: map[string]time.Time{}, wait: map[string]*pending{}}
}

func (e *Engine) lock(ruleID string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(ruleID))
	return &e.locks[h.Sum32()%uint32(len(e.locks))]
}

// OnObservations evaluates every observation against the active rules of its datastream.
func (e *Engine) OnObservations(ctx context.Context, obs []ingest.Observation) {
	for _, o := range obs {
		rules, err := e.rulesFor(ctx, o.DatastreamID)
		if err != nil {
			e.log.Error("rule lookup failed", "err", err)
			continue
		}
		for _, r := range rules {
			if !applies(r, o) {
				continue
			}
			if err := e.evaluate(ctx, o, r); err != nil {
				e.log.Error("evaluation failed", "rule", r.ID, "err", err)
			}
		}
	}
}

func (e *Engine) rulesFor(ctx context.Context, dsID string) ([]rule, error) {
	e.mu.Lock()
	if rs, ok := e.rules[dsID]; ok && time.Since(e.loaded[dsID]) < 30*time.Second {
		e.mu.Unlock()
		return rs, nil
	}
	e.mu.Unlock()
	rows, err := e.pool.Query(ctx, `
		SELECT id::text, type, warning::float8, action::float8, hysteresis::float8, EXTRACT(EPOCH FROM delay)::float8
		FROM core.alarm_rule
		WHERE datastream_id = $1::uuid AND enabled AND valid_to IS NULL AND type = ANY($2)`, dsID, Evaluated)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rs []rule
	for rows.Next() {
		var r rule
		var delaySec float64
		if err := rows.Scan(&r.ID, &r.Type, &r.Warning, &r.Action, &r.Hysteresis, &delaySec); err != nil {
			return nil, err
		}
		r.Delay = time.Duration(delaySec * float64(time.Second))
		rs = append(rs, r)
	}
	e.mu.Lock()
	e.rules[dsID] = rs
	e.loaded[dsID] = time.Now()
	e.mu.Unlock()
	return rs, rows.Err()
}

// severity returns "", "warning" or "action" for the value under the rule.
func severity(r rule, v float64) string {
	switch r.Type {
	case "high":
		if r.Action != nil && v >= *r.Action {
			return "action"
		}
		if r.Warning != nil && v >= *r.Warning {
			return "warning"
		}
	case "comm_loss": // v is the silence in seconds
		if r.Action != nil && v >= *r.Action {
			return "action"
		}
		if r.Warning != nil && v >= *r.Warning {
			return "warning"
		}
	case "low", "low_battery":
		if r.Action != nil && v <= *r.Action {
			return "action"
		}
		if r.Warning != nil && v <= *r.Warning {
			return "warning"
		}
	case "power_loss":
		if v == 0 {
			return "action"
		}
	case "door_open":
		if v != 0 {
			return "warning"
		}
	}
	return ""
}

// backInBand reports whether v is inside the limits by at least the hysteresis (for clearing).
func backInBand(r rule, v float64) bool {
	switch r.Type {
	case "power_loss":
		return v != 0
	case "door_open":
		return v == 0
	}
	limit := r.Warning
	if limit == nil {
		limit = r.Action
	}
	if limit == nil {
		return true
	}
	if r.Type == "high" {
		return v < *limit-r.Hysteresis
	}
	return v > *limit+r.Hysteresis
}

// held reports whether a condition that started at since has held for the delay at time at.
func held(since, at time.Time, delay time.Duration) bool {
	return delay <= 0 || !at.Before(since.Add(delay))
}

func (e *Engine) evaluate(ctx context.Context, o ingest.Observation, r rule) error {
	if r.Type == "comm_loss" {
		// a value arrived: the communication is back
		return e.decide(ctx, o, r, "", 0, true)
	}
	if r.Type == "sensor_fault" {
		v := 0.0
		if o.Value != nil {
			v = *o.Value
		}
		if o.Quality == FaultQuality {
			return e.decide(ctx, o, r, "action", v, false)
		}
		return e.decide(ctx, o, r, "", v, true)
	}
	v := *o.Value
	sev := severity(r, v)
	return e.decide(ctx, o, r, sev, v, sev == "" && backInBand(r, v))
}

// decide raises, escalates or clears the rule's alarm for a condition (sev "" = not in alarm), honouring the delay.
// at is the time of the condition: the observation's measurement time.
func (e *Engine) decide(ctx context.Context, o ingest.Observation, r rule, sev string, v float64, clear bool) error {
	l := e.lock(r.ID)
	l.Lock()
	defer l.Unlock()
	var alarmID, state, curSev string
	err := e.pool.QueryRow(ctx, `SELECT id::text, state, severity FROM core.alarm WHERE rule_id = $1::uuid AND cleared_at IS NULL ORDER BY raised_at DESC LIMIT 1`, r.ID).
		Scan(&alarmID, &state, &curSev)
	hasActive := err == nil

	if sev == "" {
		e.forget(ctx, r.ID, nil)
	}
	switch {
	case sev != "" && !hasActive:
		if r.Delay > 0 {
			e.mu.Lock()
			p := e.wait[r.ID]
			store := p == nil
			if p == nil {
				p = &pending{since: o.MeasuredAt, r: r}
				e.wait[r.ID] = p
			}
			if worse(p.sev, sev) != p.sev {
				store = true
			}
			p.obs, p.sev, p.v, p.r = o, worse(p.sev, sev), v, r
			ok := held(p.since, o.MeasuredAt, r.Delay)
			since, psev := p.since, p.sev
			e.mu.Unlock()
			if !ok {
				if store {
					e.remember(ctx, r.ID, o, since, psev, v)
				}
				return nil
			}
			sev = psev
			e.forget(ctx, r.ID, nil)
		}
		return e.raise(ctx, o, r, sev, v)
	case sev == "action" && hasActive && curSev == "warning":
		// Escalate severity in place: record the event; the alarm row keeps the highest severity.
		if _, err := e.pool.Exec(ctx, `UPDATE core.alarm SET severity = 'action', value = $2::numeric WHERE id = $1::uuid`, alarmID, fmtNum(v)); err != nil {
			return err
		}
		_, err := e.pool.Exec(ctx, `INSERT INTO core.alarm_event (alarm_id, event, detail) VALUES ($1::uuid, 'escalated', jsonb_build_object('severity','action','value',$2::numeric))`, alarmID, fmtNum(v))
		if e.Live != nil {
			e.Live.Alarm(o.OrgID, alarmID, o.DatastreamID, "active", "action", &v)
		}
		return err
	case sev == "" && hasActive && clear:
		if _, err := e.pool.Exec(ctx, `UPDATE core.alarm SET state = 'cleared', cleared_at = now() WHERE id = $1::uuid`, alarmID); err != nil {
			return err
		}
		var val *float64
		if o.Value != nil {
			val = o.Value
		}
		detail := `{}`
		if val != nil {
			detail = `{"value":` + fmtNum(*val) + `}`
		}
		if _, err := e.pool.Exec(ctx, `INSERT INTO core.alarm_event (alarm_id, event, detail) VALUES ($1::uuid, 'cleared', $2::jsonb)`, alarmID, detail); err != nil {
			return err
		}
		e.log.Info("alarm cleared", "alarm", alarmID, "datastream", o.Key, "type", r.Type)
		cv := 0.0
		if val != nil {
			cv = *val
		}
		if e.Escalate != nil {
			e.Escalate.OnAlarm(ctx, escalate.Alarm{OrgID: o.OrgID, ID: alarmID, RuleID: r.ID, DatastreamID: o.DatastreamID, Key: o.Key, Severity: curSev, Value: cv, Event: "cleared", MeasuredAt: o.MeasuredAt})
		}
		if e.Live != nil {
			e.Live.Alarm(o.OrgID, alarmID, o.DatastreamID, "cleared", curSev, val)
		}
	}
	return nil
}

func worse(a, b string) string {
	if a == "action" || b == "action" {
		return "action"
	}
	if a != "" {
		return a
	}
	return b
}

// remember stores the start of a delay, so that a restart does not start it again. It is written when the delay
// begins and when the severity grows, not with every value.
func (e *Engine) remember(ctx context.Context, ruleID string, o ingest.Observation, since time.Time, sev string, v float64) {
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO core.alarm_pending (rule_id, org_id, datastream_id, key, since, severity, value, measured_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8)
		ON CONFLICT (rule_id) DO UPDATE SET severity = EXCLUDED.severity, value = EXCLUDED.value, measured_at = EXCLUDED.measured_at`,
		ruleID, o.OrgID, o.DatastreamID, o.Key, since, sev, v, o.MeasuredAt); err != nil && ctx.Err() == nil {
		e.log.Error("pending alarm not stored: a restart would start its delay again", "rule", ruleID, "err", err)
	}
}

// forget ends the delay of a rule, in memory and in the database. only != nil ends it only when it is still that one.
// The database is touched only when a delay was waiting, so a value in band costs nothing.
func (e *Engine) forget(ctx context.Context, ruleID string, only *pending) {
	e.mu.Lock()
	p := e.wait[ruleID]
	if p == nil || (only != nil && p != only) {
		e.mu.Unlock()
		return
	}
	delete(e.wait, ruleID)
	e.mu.Unlock()
	if _, err := e.pool.Exec(ctx, `DELETE FROM core.alarm_pending WHERE rule_id = $1::uuid`, ruleID); err != nil && ctx.Err() == nil {
		e.log.Error("pending alarm not removed", "rule", ruleID, "err", err)
	}
}

// restore takes back the delays that were waiting when the server stopped. A delay is dropped when its rule was
// changed or disabled, when an alarm of the rule is open, or when the newest stored value of the datastream is not in
// the condition any more (the condition ended while the server was down). For comm_loss the clock decides right
// after: Run checks the silence before it raises anything.
func (e *Engine) restore(ctx context.Context) {
	rows, err := e.pool.Query(ctx, `
		SELECT p.rule_id::text, p.org_id::text, p.datastream_id::text, p.key, p.since, p.severity, p.value, p.measured_at,
		       r.type, r.warning::float8, r.action::float8, r.hysteresis::float8, EXTRACT(EPOCH FROM r.delay)::float8,
		       (r.enabled AND r.valid_to IS NULL AND r.type = ANY($1)
		         AND NOT EXISTS (SELECT 1 FROM core.alarm a WHERE a.rule_id = p.rule_id AND a.cleared_at IS NULL)),
		       l.value::float8, l.quality, l.measured_at
		FROM core.alarm_pending p JOIN core.alarm_rule r ON r.id = p.rule_id
		LEFT JOIN LATERAL (SELECT o.value, o.quality, o.measured_at FROM core.observation o WHERE o.datastream_id = p.datastream_id ORDER BY o.measured_at DESC LIMIT 1) l ON true`, Evaluated)
	if err != nil {
		e.log.Error("pending alarms not restored: their delays start again", "err", err)
		return
	}
	var keep []*pending
	var drop []string
	for rows.Next() {
		p := &pending{}
		var delay float64
		var current bool
		var lv *float64
		var lq *string
		var lat *time.Time
		if err := rows.Scan(&p.r.ID, &p.obs.OrgID, &p.obs.DatastreamID, &p.obs.Key, &p.since, &p.sev, &p.v, &p.obs.MeasuredAt,
			&p.r.Type, &p.r.Warning, &p.r.Action, &p.r.Hysteresis, &delay, &current, &lv, &lq, &lat); err != nil {
			e.log.Error("pending alarm not restored", "err", err)
			continue
		}
		p.r.Delay = time.Duration(delay * float64(time.Second))
		v := p.v
		p.obs.Value = &v
		if p.r.Type == "sensor_fault" {
			p.obs.Quality = FaultQuality
		}
		if !current || p.r.Delay <= 0 {
			drop = append(drop, p.r.ID)
			continue
		}
		if p.r.Type != "comm_loss" && lat != nil && lat.After(p.obs.MeasuredAt) {
			// a newer value was stored after the row was written: it decides
			sev, lval, ok := stillHolds(p.r, lv, deref(lq))
			if !ok {
				drop = append(drop, p.r.ID)
				continue
			}
			p.sev, p.v, p.obs.MeasuredAt = worse(p.sev, sev), lval, *lat
			p.obs.Value = &lval
		}
		keep = append(keep, p)
	}
	rows.Close()
	e.mu.Lock()
	for _, p := range keep {
		if e.wait[p.r.ID] == nil { // a value that came in meanwhile is newer than the stored row
			e.wait[p.r.ID] = p
		}
	}
	e.mu.Unlock()
	for _, id := range drop {
		_, _ = e.pool.Exec(ctx, `DELETE FROM core.alarm_pending WHERE rule_id = $1::uuid`, id)
	}
	if len(keep)+len(drop) > 0 {
		e.log.Info("pending alarm delays restored", "kept", len(keep), "dropped", len(drop))
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// stillHolds says whether a stored value is in the condition of a rule (not comm_loss), as evaluate would. A value the
// rule is not evaluated on (no number, a faulty sensor) changes nothing: the delay goes on.
func stillHolds(r rule, value *float64, quality string) (sev string, v float64, ok bool) {
	if r.Type == "sensor_fault" {
		if value != nil {
			v = *value
		}
		return "action", v, quality == FaultQuality
	}
	if value == nil || quality == FaultQuality {
		return "", 0, true
	}
	sev = severity(r, *value)
	return sev, *value, sev != ""
}

// Run checks on a clock until ctx ends: pending delays whose time has come, and comm_loss rules.
func (e *Engine) Run(ctx context.Context) {
	e.restore(ctx)
	// the silence first: a restored comm_loss delay whose communication came back must not raise
	if err := e.checkCommLoss(ctx, time.Now()); err != nil && ctx.Err() == nil {
		e.log.Error("comm_loss check failed", "err", err)
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var lastComm, lastShelf time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			e.raiseDue(ctx, now)
			if now.Sub(lastShelf) >= 5*time.Second {
				lastShelf = now
				e.releaseShelves(ctx)
			}
			if now.Sub(lastComm) >= 5*time.Second {
				lastComm = now
				if err := e.checkCommLoss(ctx, now); err != nil && ctx.Err() == nil {
					e.log.Error("comm_loss check failed", "err", err)
				}
			}
		}
	}
}

// releaseShelves returns the alarms whose shelf ran out to the list (spec 035).
func (e *Engine) releaseShelves(ctx context.Context) {
	ch, err := alarmmgmt.ReleaseExpired(ctx, e.pool)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Error("shelf release failed", "err", err)
		}
		return
	}
	for _, c := range ch {
		e.log.Info("alarm back from the shelf", "alarm", c.AlarmID, "state", c.State)
		if e.Live != nil {
			e.Live.Alarm(c.OrgID, c.AlarmID, c.DatastreamID, c.State, c.Severity, c.Value)
		}
	}
}

// raiseDue raises the alarms whose condition has held for the delay with no newer value ending it.
func (e *Engine) raiseDue(ctx context.Context, now time.Time) {
	e.mu.Lock()
	var due []*pending
	for _, p := range e.wait {
		if held(p.since, now, p.r.Delay) {
			due = append(due, p)
		}
	}
	e.mu.Unlock()
	for _, p := range due {
		if err := e.raisePending(ctx, p, now); err != nil {
			e.log.Error("delayed alarm failed", "rule", p.r.ID, "err", err)
		}
	}
}

// raisePending raises the alarm of a delay that ran out. It takes the delay out of the waiting set under the lock of
// its rule, and only when it is still the very same delay: a value that ended the condition meanwhile removed it (or
// began a new one), and then nothing is raised (audit, phase 13 — the copy taken by raiseDue used to be decided again
// and began a delay of its own for a condition that was over).
func (e *Engine) raisePending(ctx context.Context, p *pending, now time.Time) error {
	l := e.lock(p.r.ID)
	l.Lock()
	defer l.Unlock()
	e.mu.Lock()
	if e.wait[p.r.ID] != p || !held(p.since, now, p.r.Delay) {
		e.mu.Unlock()
		return nil
	}
	delete(e.wait, p.r.ID)
	o, r, sev, v, since := p.obs, p.r, p.sev, p.v, p.since
	e.mu.Unlock()
	if _, err := e.pool.Exec(ctx, `DELETE FROM core.alarm_pending WHERE rule_id = $1::uuid`, r.ID); err != nil && ctx.Err() == nil {
		e.log.Error("pending alarm not removed", "rule", r.ID, "err", err)
	}
	// a rule that was changed or disabled in the meantime raises nothing
	var current bool
	if err := e.pool.QueryRow(ctx, `SELECT valid_to IS NULL AND enabled FROM core.alarm_rule WHERE id = $1::uuid`, r.ID).Scan(&current); err != nil || !current {
		return nil
	}
	if r.Type == "comm_loss" {
		o.MeasuredAt = now.UTC()
	}
	o.MeasuredAt = maxTime(o.MeasuredAt, since.Add(r.Delay))
	return e.raise(ctx, o, r, sev, v)
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// checkCommLoss evaluates comm_loss rules: the silence is the time since the newest value was received (or since the
// rule took effect, when the datastream has no value yet).
func (e *Engine) checkCommLoss(ctx context.Context, now time.Time) error {
	rows, err := e.pool.Query(ctx, `
		SELECT r.id::text, r.org_id::text, r.datastream_id::text, d.key, r.warning::float8, r.action::float8, EXTRACT(EPOCH FROM r.delay)::float8,
		       EXTRACT(EPOCH FROM d.expected_interval)::float8,
		       greatest(r.valid_from, (SELECT o.received_at FROM core.observation o WHERE o.datastream_id = d.id ORDER BY o.measured_at DESC LIMIT 1))
		FROM core.alarm_rule r JOIN core.datastream d ON d.id = r.datastream_id
		WHERE r.type = 'comm_loss' AND r.enabled AND r.valid_to IS NULL`)
	if err != nil {
		return err
	}
	type item struct {
		r    rule
		o    ingest.Observation
		last time.Time
	}
	var list []item
	for rows.Next() {
		var it item
		var delay float64
		var interval *float64
		if err := rows.Scan(&it.r.ID, &it.o.OrgID, &it.o.DatastreamID, &it.o.Key, &it.r.Warning, &it.r.Action, &delay, &interval, &it.last); err != nil {
			rows.Close()
			return err
		}
		it.r.Type = "comm_loss"
		it.r.Delay = time.Duration(delay * float64(time.Second))
		if it.r.Warning == nil && it.r.Action == nil {
			if interval == nil || *interval <= 0 {
				continue // nothing to compare with (refused when saved)
			}
			a := *interval * 1.5
			it.r.Action = &a
		}
		list = append(list, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, it := range list {
		silence := now.Sub(it.last).Seconds()
		sev := severity(it.r, silence)
		it.o.MeasuredAt = now.UTC()
		v := float64(int64(silence))
		// values clear the alarm as they arrive; the clock clears it too (a rule saved a moment ago is not yet in
		// the rule cache of the observations)
		if err := e.decide(ctx, it.o, it.r, sev, v, sev == ""); err != nil {
			e.log.Error("comm_loss evaluation failed", "rule", it.r.ID, "err", err)
		}
	}
	return nil
}

func (e *Engine) raise(ctx context.Context, o ingest.Observation, r rule, sev string, v float64) error {
	// a shelved rule (spec 035): the alarm is recorded, but not annunciated — no notification, no escalation
	shelved := alarmmgmt.ShelvedUntil(ctx, e.pool, r.ID, "")
	state := "active"
	if shelved != nil {
		state = "suppressed"
	}
	var alarmID string
	err := e.pool.QueryRow(ctx, `
		INSERT INTO core.alarm (org_id, rule_id, datastream_id, severity, retrospective, value, detail, state, shelved_until)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6::numeric, jsonb_build_object('key', $7::text, 'measured_at', $8::timestamptz, 'type', $9::text), $10, $11)
		ON CONFLICT (rule_id) WHERE cleared_at IS NULL DO NOTHING
		RETURNING id::text`, o.OrgID, r.ID, o.DatastreamID, sev, o.Backfilled, fmtNum(v), o.Key, o.MeasuredAt, r.Type, state, shelved).Scan(&alarmID)
	if errors.Is(err, pgx.ErrNoRows) {
		// another server process raised the alarm of this rule in the same moment: one open alarm per rule
		e.log.Info("alarm of the rule is already open", "rule", r.ID)
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO core.alarm_event (alarm_id, event, detail) VALUES ($1::uuid, 'raised', jsonb_build_object('severity',$2::text,'value',$3::numeric,'type',$4::text,'delay_s',$5::float8,'shelved',$6::boolean))`,
		alarmID, sev, fmtNum(v), r.Type, r.Delay.Seconds(), shelved != nil); err != nil {
		return err
	}
	if o.Backfilled {
		if _, err := e.pool.Exec(ctx, `INSERT INTO core.alarm_event (alarm_id, event, detail) VALUES ($1::uuid, 'retrospective', '{}'::jsonb)`, alarmID); err != nil {
			return err
		}
	}
	e.log.Warn("alarm raised", "alarm", alarmID, "type", r.Type, "severity", sev, "datastream", o.Key, "value", v, "retrospective", o.Backfilled)
	metrics.AlarmsRaised.Inc(sev)
	if !o.ReceivedAt.IsZero() && !o.Backfilled && r.Delay == 0 {
		metrics.AlarmLatency.Observe(time.Since(o.ReceivedAt).Seconds())
	}
	if e.Live != nil {
		e.Live.Alarm(o.OrgID, alarmID, o.DatastreamID, state, sev, &v)
	}
	if shelved != nil {
		return nil
	}

	if e.Escalate != nil && e.Escalate.OnAlarm(ctx, escalate.Alarm{OrgID: o.OrgID, ID: alarmID, RuleID: r.ID, DatastreamID: o.DatastreamID, Key: o.Key, Severity: sev, Value: v, Event: "raised", MeasuredAt: o.MeasuredAt, Retrospective: o.Backfilled}) {
		return nil
	}
	what := fmt.Sprintf("%s = %s", o.Key, fmtNum(v))
	if r.Type == "comm_loss" {
		what = fmt.Sprintf("%s: no data for %s s", o.Key, fmtNum(v))
	}
	subject := fmt.Sprintf("[ctrl32] %s alarm: %s", sev, what)
	body := fmt.Sprintf("Alarm %s\nRule: %s (%s)\nDatastream: %s\nValue: %s\nMeasured at: %s\nRetrospective (backfilled data): %v\n",
		alarmID, r.ID, r.Type, o.Key, fmtNum(v), o.MeasuredAt.Format(time.RFC3339), o.Backfilled)
	delivered, nerr := e.notif.Send(ctx, subject, body)
	event := "notified"
	detail := `{"channel":"email"}`
	if nerr != nil {
		event = "delivery_failed"
		detail = `{"channel":"email","error":` + strconv.Quote(nerr.Error()) + `}`
		e.log.Error("notification failed", "security", true, "alarm", alarmID, "err", nerr)
	} else if !delivered {
		detail = `{"channel":"email","skipped":"smtp not configured"}`
	}
	_, err = e.pool.Exec(ctx, `INSERT INTO core.alarm_event (alarm_id, event, detail) VALUES ($1::uuid, $2, $3::jsonb)`, alarmID, event, detail)
	return err
}

func fmtNum(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
