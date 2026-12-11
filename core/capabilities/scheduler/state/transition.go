package state

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Storage layout:
//
//	sch/<id>        one schedule, JSON encoded. It stays after the schedule ends, with its terminal status
//	due/<minute>    JSON list of schedule IDs whose next event falls in that minute
//	org/<org>       the org's count of non-terminal schedules, as a decimal string
//	cursor          the last fully processed minute, as RFC3339

const (
	schPrefix    = "sch/"
	duePrefix    = "due/"
	orgPrefix    = "org/"
	cursorKey    = "cursor"
	minuteLayout = time.RFC3339 // minutes are stored truncated, so seconds are always zero
)

func schKey(id string) string { return schPrefix + id }

func dueKey(minute time.Time) string { return duePrefix + minute.UTC().Format(minuteLayout) }

func orgKey(org string) string { return orgPrefix + org }

// minuteOf truncates t to its minute, in UTC.
func minuteOf(t time.Time) time.Time {
	return t.UTC().Truncate(time.Minute)
}

// Transition runs one scheduling round over kv. It applies the requests in
// order, handles every schedule whose next event is at or before now, and
// moves the cursor. It is pure with respect to its inputs, so every node that
// runs it over the same state with the same config, requests and now gets the
// same outcome.
func Transition(kv KV, cfg Config, requests []Request, now time.Time) (Outcome, error) {
	var out Outcome

	// The first minute this round reads is cursor+1, or now's minute on the
	// first ever round.
	nowMinute := minuteOf(now)
	cursor, err := readCursor(kv)
	if err != nil {
		return Outcome{}, err
	}
	from := nowMinute
	if !cursor.IsZero() {
		from = cursor.Add(time.Minute)
	}

	// 1. Apply requests in the given order. A Cancel or MarkSuccess in the same
	// round as a due time wins, because the walk below skips terminal schedules.
	for _, req := range requests {
		res, err := applyRequest(kv, cfg, req, from, now)
		if err != nil {
			return Outcome{}, err
		}
		out.Results = append(out.Results, res)
	}

	// 2. Walk the buckets from the first unread minute to now's minute. Handle
	// each schedule once, then re-bucket it or drop it from the buckets when it
	// ends. IDs of schedules that ended in the meantime are skipped.
	//
	// Each bucket is read when it is processed, not up front. A schedule that
	// fires from an earlier bucket can move into a later one in this same
	// round, and the later bucket must see it. When it is read there again, its
	// NextFire is already past now, so it is kept and does not fire twice.
	for minute := from; !minute.After(nowMinute); minute = minute.Add(time.Minute) {
		key := dueKey(minute)
		ids, err := readBucket(kv, key)
		if err != nil {
			return Outcome{}, err
		}
		kept := make([]string, 0, len(ids))
		for _, id := range ids {
			raw, err := kv.Read([]byte(schKey(id)))
			if err != nil {
				return Outcome{}, err
			}
			if raw == nil {
				continue
			}
			s, err := decodeSchedule(raw)
			if err != nil {
				return Outcome{}, fmt.Errorf("corrupt schedule %q: %w", id, err)
			}
			if s.Status.Terminal() {
				// Ended by a request after it was bucketed.
				continue
			}
			firing, changed := step(&s, now)
			if firing != nil {
				out.Firings = append(out.Firings, *firing)
			}
			if changed {
				if err := writeSchedule(kv, s); err != nil {
					return Outcome{}, err
				}
			}
			if s.Status.Terminal() {
				if err := addToOrg(kv, s.Org, -1); err != nil {
					return Outcome{}, err
				}
				continue
			}
			nextBucket := dueKey(minuteOf(nextEventTime(s)))
			if nextBucket == key {
				kept = append(kept, id)
			} else if changed {
				if err := addToBucket(kv, nextBucket, id); err != nil {
					return Outcome{}, err
				}
			}
			// Unchanged and in another bucket: that bucket already holds it.
		}
		// 3. Rewrite or delete the processed bucket. The current minute's bucket
		// is read again next round, because it can still hold later events.
		if len(kept) == 0 {
			if err := kv.Delete([]byte(key)); err != nil {
				return Outcome{}, err
			}
		} else {
			sort.Strings(kept)
			if err := writeBucket(kv, key, kept); err != nil {
				return Outcome{}, err
			}
		}
	}

	// 4. Move the cursor to the minute before now's minute. The current minute
	// is processed again next round.
	if err := writeCursor(kv, nowMinute.Add(-time.Minute)); err != nil {
		return Outcome{}, err
	}

	return out, nil
}

// step moves a non-terminal schedule forward to now. It returns the firing it
// produced, if any, and whether s changed.
func step(s *Schedule, now time.Time) (*Firing, bool) {
	if s.Kind == OneTime {
		if now.Before(s.Start) {
			return nil, false
		}
		f := &Firing{FireNumber: 1, Due: s.Start, Status: FireFired}
		s.NextFire = 2
		end(s, Fired, now)
		f.Schedule = *s
		return f, true
	}

	if endReached(*s, now) {
		// Past the end, only the end matters. Regular due times missed on the
		// way are not fired.
		if !s.TerminateOnSuccess {
			end(s, Fired, now)
			return nil, true
		}
		f := &Firing{FireNumber: lastRegularFire(*s) + 1, Due: s.End, Status: FireConditionNeverMet}
		s.NextFire = f.FireNumber + 1
		end(s, ConditionNeverMet, now)
		f.Schedule = *s
		return f, true
	}

	fireNumber, due, ok := latestDue(*s, now)
	if !ok || fireNumber < s.NextFire {
		return nil, false
	}
	s.NextFire = fireNumber + 1
	s.Status = Active
	return &Firing{Schedule: *s, FireNumber: fireNumber, Due: due, Status: FireFired}, true
}

// end moves s to a terminal status.
func end(s *Schedule, status Status, now time.Time) {
	s.Status = status
	s.EndedAt = now
}

// applyRequest applies one request. firstUnread is the earliest minute this
// round reads. A new schedule whose next event is before it goes in that
// minute's bucket instead, so it is read this round. Otherwise its bucket would
// never be read again.
func applyRequest(kv KV, cfg Config, req Request, firstUnread, now time.Time) (Result, error) {
	switch req.Kind {
	case Create:
		if req.Schedule == nil {
			return Result{RequestID: req.ID, Code: InvalidRequest, Detail: "missing schedule"}, nil
		}
		existing, err := kv.Read([]byte(schKey(req.ID)))
		if err != nil {
			return Result{}, err
		}
		if existing != nil {
			// Retried create: the ID is the idempotency key. This holds for a
			// schedule that already ended too.
			return Result{RequestID: req.ID, Code: Accepted}, nil
		}
		s := *req.Schedule
		s.ID = req.ID
		s.NextFire = 1
		s.Status = Pending
		s.EndedAt = time.Time{}
		if cfg.MaxActivePerOrg > 0 {
			active, err := readOrg(kv, s.Org)
			if err != nil {
				return Result{}, err
			}
			if active >= cfg.MaxActivePerOrg {
				return Result{
					RequestID: req.ID,
					Code:      LimitReached,
					Detail:    fmt.Sprintf("limit=%d active=%d", cfg.MaxActivePerOrg, active),
				}, nil
			}
		}
		if err := writeSchedule(kv, s); err != nil {
			return Result{}, err
		}
		if err := addToOrg(kv, s.Org, 1); err != nil {
			return Result{}, err
		}
		bucket := minuteOf(nextEventTime(s))
		if bucket.Before(firstUnread) {
			bucket = firstUnread
		}
		if err := addToBucket(kv, dueKey(bucket), s.ID); err != nil {
			return Result{}, err
		}
		return Result{RequestID: req.ID, Code: Accepted}, nil
	case Cancel, MarkSuccess:
		existing, err := kv.Read([]byte(schKey(req.ID)))
		if err != nil {
			return Result{}, err
		}
		if existing == nil {
			return Result{RequestID: req.ID, Code: NotFound, Detail: "schedule not found"}, nil
		}
		s, err := decodeSchedule(existing)
		if err != nil {
			return Result{}, fmt.Errorf("corrupt schedule %q: %w", req.ID, err)
		}
		if s.Owner != req.Owner || s.Name != req.Name {
			// Another workflow's schedule. Answer as if it did not exist, so
			// the caller learns nothing about it.
			return Result{RequestID: req.ID, Code: NotFound, Detail: "schedule not found"}, nil
		}
		if s.Status.Terminal() {
			return Result{RequestID: req.ID, Code: InvalidState, Detail: "schedule is " + s.Status.String()}, nil
		}
		next := Cancelled
		if req.Kind == MarkSuccess {
			if s.Kind != Interval || !s.TerminateOnSuccess || s.Status != Active {
				return Result{
					RequestID: req.ID,
					Code:      InvalidState,
					Detail: fmt.Sprintf("only an active interval schedule with terminate_on_success can be marked successful, schedule is %s %s terminate_on_success=%t",
						s.Status, s.Kind, s.TerminateOnSuccess),
				}, nil
			}
			next = Success
		}
		end(&s, next, now)
		if err := writeSchedule(kv, s); err != nil {
			return Result{}, err
		}
		if err := addToOrg(kv, s.Org, -1); err != nil {
			return Result{}, err
		}
		// The ID stays in its due/ bucket and is skipped when read.
		return Result{RequestID: req.ID, Code: Accepted}, nil
	default:
		return Result{RequestID: req.ID, Code: InvalidRequest, Detail: "unknown request kind"}, nil
	}
}

func readOrg(kv KV, org string) (int, error) {
	raw, err := kv.Read([]byte(orgKey(org)))
	if err != nil {
		return 0, err
	}
	if raw == nil {
		return 0, nil
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil {
		return 0, fmt.Errorf("corrupt org count %q: %w", org, err)
	}
	return n, nil
}

// addToOrg adds delta to the org's active count. The key is deleted at zero.
func addToOrg(kv KV, org string, delta int) error {
	n, err := readOrg(kv, org)
	if err != nil {
		return err
	}
	n += delta
	if n <= 0 {
		return kv.Delete([]byte(orgKey(org)))
	}
	return kv.Write([]byte(orgKey(org)), []byte(strconv.Itoa(n)))
}

func readCursor(kv KV) (time.Time, error) {
	raw, err := kv.Read([]byte(cursorKey))
	if err != nil {
		return time.Time{}, err
	}
	if raw == nil {
		return time.Time{}, nil
	}
	return time.Parse(minuteLayout, string(raw))
}

func writeCursor(kv KV, minute time.Time) error {
	return kv.Write([]byte(cursorKey), []byte(minute.UTC().Format(minuteLayout)))
}

func readBucket(kv KV, key string) ([]string, error) {
	raw, err := kv.Read([]byte(key))
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, fmt.Errorf("corrupt bucket %q: %w", key, err)
	}
	return ids, nil
}

func writeBucket(kv KV, key string, ids []string) error {
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return kv.Write([]byte(key), raw)
}

func addToBucket(kv KV, key, id string) error {
	ids, err := readBucket(kv, key)
	if err != nil {
		return err
	}
	for _, existing := range ids {
		if existing == id {
			return nil
		}
	}
	ids = append(ids, id)
	sort.Strings(ids)
	return writeBucket(kv, key, ids)
}

func writeSchedule(kv KV, s Schedule) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return kv.Write([]byte(schKey(s.ID)), raw)
}

func decodeSchedule(raw []byte) (Schedule, error) {
	var s Schedule
	err := json.Unmarshal(raw, &s)
	return s, err
}

// BucketIDs returns the sorted IDs of a due bucket, for tests and debugging.
func BucketIDs(kv KV, minute time.Time) ([]string, error) {
	return readBucket(kv, dueKey(minuteOf(minute)))
}

// StoredSchedule reads sch/<id>, for tests and debugging. Returns nil when the
// schedule does not exist.
func StoredSchedule(kv KV, id string) (*Schedule, error) {
	raw, err := kv.Read([]byte(schKey(id)))
	if err != nil || raw == nil {
		return nil, err
	}
	s, err := decodeSchedule(raw)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// Cursor returns the last fully processed minute, for tests and debugging.
func Cursor(kv KV) (time.Time, error) {
	return readCursor(kv)
}

// KeyForSchedule exposes sch/<id>, for tests.
func KeyForSchedule(id string) string { return schKey(id) }

// KeyForBucket exposes due/<minute>, for tests.
func KeyForBucket(minute time.Time) string { return dueKey(minuteOf(minute)) }

// IsDueKey reports whether key is a due/ bucket, for tests.
func IsDueKey(key string) bool { return strings.HasPrefix(key, duePrefix) }

// ActiveInOrg returns the org's count of non-terminal schedules, for tests and debugging.
func ActiveInOrg(kv KV, org string) (int, error) {
	return readOrg(kv, org)
}

// IsOrgKey reports whether key is an org/ counter, for tests.
func IsOrgKey(key string) bool { return strings.HasPrefix(key, orgPrefix) }
