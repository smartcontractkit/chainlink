package state

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Storage layout:
//
//	sch/<id>        one schedule, JSON encoded
//	due/<minute>    JSON list of schedule IDs whose next due time falls in that minute
//	cursor          the last fully processed minute, as RFC3339

const (
	schPrefix    = "sch/"
	duePrefix    = "due/"
	cursorKey    = "cursor"
	minuteLayout = time.RFC3339 // minutes are stored truncated, so seconds are always zero
)

func schKey(id string) string { return schPrefix + id }

func dueKey(minute time.Time) string { return duePrefix + minute.UTC().Format(minuteLayout) }

// minuteOf truncates t to its minute, in UTC.
func minuteOf(t time.Time) time.Time {
	return t.UTC().Truncate(time.Minute)
}

// Transition runs one scheduling round over kv: it applies the requests in
// order, fires every schedule whose latest due time is at or before now, and
// moves the cursor. It is pure with respect to its inputs, so every node that
// runs it over the same state with the same requests and now gets the same
// outcome.
func Transition(kv KV, requests []Request, now time.Time) (Outcome, error) {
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

	// 1. Apply requests in the given order.
	for _, req := range requests {
		res, err := applyRequest(kv, req, from)
		if err != nil {
			return Outcome{}, err
		}
		out.Results = append(out.Results, res)
	}

	// 2. Walk the buckets from the first unread minute to now's minute. Fire
	// each due schedule once at its latest due time, then re-bucket it or
	// delete it. Stale IDs left in buckets by deletes are skipped.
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
				// Stale ID, the schedule was cancelled, completed or exhausted.
				continue
			}
			s, err := decodeSchedule(raw)
			if err != nil {
				return Outcome{}, fmt.Errorf("corrupt schedule %q: %w", id, err)
			}
			fireNumber, due, ok := latestDue(s, now)
			if !ok || fireNumber < s.NextFire {
				// Not due yet. Keep the ID if this bucket still holds its next due time.
				if minuteOf(dueTime(s, s.NextFire)).Equal(minute) {
					kept = append(kept, id)
				}
				continue
			}
			s.NextFire = fireNumber + 1
			out.Firings = append(out.Firings, Firing{Schedule: s, FireNumber: fireNumber, Due: due})
			if exhausted(s, fireNumber) {
				if err := kv.Delete([]byte(schKey(id))); err != nil {
					return Outcome{}, err
				}
				continue
			}
			if err := writeSchedule(kv, s); err != nil {
				return Outcome{}, err
			}
			nextBucket := dueKey(minuteOf(dueTime(s, s.NextFire)))
			if nextBucket == key {
				kept = append(kept, id)
			} else {
				if err := addToBucket(kv, nextBucket, id); err != nil {
					return Outcome{}, err
				}
			}
		}
		// 3. Rewrite or delete the processed bucket. The current minute's bucket
		// is read again next round, because it can still hold later due times.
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

// applyRequest applies one request. firstUnread is the earliest minute this
// round reads. A new schedule whose first due time is before it goes in that
// minute's bucket instead, so it is read this round and fires at its latest due
// time. Otherwise its bucket would never be read again.
func applyRequest(kv KV, req Request, firstUnread time.Time) (Result, error) {
	switch req.Kind {
	case Create:
		if req.Schedule == nil {
			return Result{RequestID: req.ID, Reason: "missing schedule"}, nil
		}
		existing, err := kv.Read([]byte(schKey(req.ID)))
		if err != nil {
			return Result{}, err
		}
		if existing != nil {
			// Retried create: the ID is the idempotency key.
			return Result{RequestID: req.ID, Accepted: true}, nil
		}
		s := *req.Schedule
		s.ID = req.ID
		if s.NextFire == 0 {
			s.NextFire = 1
		}
		if err := writeSchedule(kv, s); err != nil {
			return Result{}, err
		}
		bucket := minuteOf(dueTime(s, s.NextFire))
		if bucket.Before(firstUnread) {
			bucket = firstUnread
		}
		if err := addToBucket(kv, dueKey(bucket), s.ID); err != nil {
			return Result{}, err
		}
		return Result{RequestID: req.ID, Accepted: true}, nil
	case Cancel, Complete:
		existing, err := kv.Read([]byte(schKey(req.ID)))
		if err != nil {
			return Result{}, err
		}
		if existing == nil {
			return Result{RequestID: req.ID, Reason: "schedule not found"}, nil
		}
		s, err := decodeSchedule(existing)
		if err != nil {
			return Result{}, fmt.Errorf("corrupt schedule %q: %w", req.ID, err)
		}
		if s.Owner != req.Owner || s.Name != req.Name {
			// Another workflow's schedule. Answer as if it did not exist, so
			// the caller learns nothing about it.
			return Result{RequestID: req.ID, Reason: "schedule not found"}, nil
		}
		if err := kv.Delete([]byte(schKey(req.ID))); err != nil {
			return Result{}, err
		}
		// The ID stays in its due/ bucket and is skipped when read, so a delete
		// is one key.
		return Result{RequestID: req.ID, Accepted: true}, nil
	default:
		return Result{RequestID: req.ID, Reason: "unknown request kind"}, nil
	}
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
