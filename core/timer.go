package core

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TimerFeedName is the name of the core's optional timer feed.
//
// The name is reserved. A manifest feed or resource feed that uses it is
// refused when the session is built, because one origin has to mean one
// feed.
const TimerFeedName = "timer"

// TimerFeed returns the core's optional timer feed.
//
// The feed wakes the session on a schedule the subscription names: a
// five-field cron expression or a Go duration. It does not run until the
// model subscribes to it with feeds (action: "subscribe"), and it keeps firing until
// jobs (action: "cancel") stops it.
//
// The schedule is local time. A cron expression is minute hour day of
// month month day of week, with the usual *, list, range and step forms.
// A duration is a Go duration of at least one second, such as 5m or 1h30m.
func TimerFeed() FeedSpec {
	return timerFeed(time.Now, newTimer)
}

// newTimer waits one schedule interval and returns the channel that fires
// and the function that releases the timer when the wait ends another way.
func newTimer(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

// timerNextFire returns the absolute instant a timer instance's schedule
// fires next after at, along with the parsed schedule. The timer runner and
// the hibernation eligibility sample share it, so both read one schedule
// rule.
func timerNextFire(scope map[string]string, at time.Time) (time.Time, timerSchedule, error) {
	schedule, err := parseTimerSchedule(scope["schedule"])
	if err != nil {
		return time.Time{}, nil, err
	}
	next, err := schedule.next(at)
	if err != nil {
		return time.Time{}, nil, err
	}
	return next, schedule, nil
}

// timerFeed is TimerFeed with the clock and the wait handed in, so a test
// drives a tick without sleeping.
func timerFeed(now func() time.Time, after func(time.Duration) (<-chan time.Time, func())) FeedSpec {
	const scheduleField = "schedule"
	return FeedSpec{
		Name:        TimerFeedName,
		Description: "Wake on a schedule.",
		Optional:    true,
		// A timer the model subscribed to is the model's to watch: waking
		// an idle session is what the subscription asked for.
		OnIdle: OnIdleWake,
		// A tick that arrives while the session is busy is one wake, not a
		// backlog: the latest tick is enough to say the schedule fired.
		MaxPending: 1,
		Scope: []FeedScopeField{{
			Name:        scheduleField,
			Type:        "string",
			Description: "a five-field cron expression (minute hour day month weekday) or a Go duration such as 5m",
		}},
		ValidateScope: func(scope map[string]string) error {
			_, _, err := timerNextFire(scope, now())
			return err
		},
		Run: func(ctx context.Context, io FeedIO) error {
			_, schedule, err := timerNextFire(io.Scope, now())
			if err != nil {
				return err
			}
			// A stopped or interrupted timer has no wake armed.
			defer io.publishArmedWake(time.Time{})
			for {
				current := now()
				next, err := schedule.next(current)
				if err != nil {
					return err
				}
				wait := next.Sub(current)
				if wait < 0 {
					wait = 0
				}
				fired, stop := after(wait)
				io.publishArmedWake(next)
				select {
				case <-ctx.Done():
					stop()
					return ctx.Err()
				case <-fired:
					stop()
				}
				// A tick in flight is not a stable armed wake: the session
				// blocks hibernation until the next wake is published.
				io.publishArmedWake(time.Time{})
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := io.Emit("", timerText(now(), io.Scope[scheduleField]), nil, nil); err != nil {
					return err
				}
			}
		},
	}
}

// timerText is the message one tick delivers. The schedule is named
// beside the time, so a reader of the input knows which timer fired.
func timerText(at time.Time, schedule string) string {
	return fmt.Sprintf("timer fired at %s (schedule: %s)", at.Format(time.RFC3339), schedule)
}

// timerSchedule is when a timer fires next.
type timerSchedule interface {
	// next returns the first time after the given time at which the
	// schedule fires.
	next(after time.Time) (time.Time, error)
}

// intervalSchedule fires once per fixed interval.
type intervalSchedule struct {
	every time.Duration
}

func (s intervalSchedule) next(after time.Time) (time.Time, error) {
	return after.Add(s.every), nil
}

// parseTimerSchedule reads a schedule a subscription names.
//
// A Go duration is the simple form. Anything else is a five-field cron
// expression, and a value that is neither names both forms in its
// refusal.
func parseTimerSchedule(text string) (timerSchedule, error) {
	schedule := strings.TrimSpace(text)
	if schedule == "" {
		return nil, fmt.Errorf("the timer schedule is required")
	}
	if every, err := time.ParseDuration(schedule); err == nil {
		if every < time.Second {
			return nil, fmt.Errorf("the timer schedule %q is shorter than one second", schedule)
		}
		return intervalSchedule{every: every}, nil
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return nil, fmt.Errorf("the timer schedule %q is neither a Go duration nor a five-field cron expression", schedule)
	}
	return parseCronSchedule(fields, schedule)
}

// cronSchedule is a five-field cron expression.
type cronSchedule struct {
	// expr is the expression the subscription named, for the refusal
	// that says no time matches it.
	expr string
	// minute, hour, dom, month and dow are the values the fields accept.
	minute cronField
	hour   cronField
	dom    cronField
	month  cronField
	dow    cronField
	// domStar and dowStar report that the field is the whole range. A
	// cron expression combines the two day fields with or when both are
	// restricted, and with the other when one is a star.
	domStar bool
	dowStar bool
}

func (s cronSchedule) next(after time.Time) (time.Time, error) {
	// A cron expression has no seconds field, so the next fire is on a
	// minute boundary. The search is bounded: a schedule that names a
	// date that never arrives is refused rather than searched forever.
	next := after.Truncate(time.Minute).Add(time.Minute)
	limit := next.Add(5 * 366 * 24 * time.Hour)
	for next.Before(limit) {
		if s.month.has(int(next.Month())) &&
			s.dayMatches(next) &&
			s.hour.has(next.Hour()) &&
			s.minute.has(next.Minute()) {
			return next, nil
		}
		next = next.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("the cron schedule %q does not fire within five years", s.expr)
}

// dayMatches combines the day-of-month and day-of-week fields the way
// cron does. Either one matches when both are restricted. The restricted
// field decides when the other is a star.
func (s cronSchedule) dayMatches(t time.Time) bool {
	dom := s.dom.has(t.Day())
	dow := s.dow.has(int(t.Weekday()))
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	default:
		return dom || dow
	}
}

// parseCronSchedule reads the five fields of a cron expression.
func parseCronSchedule(fields []string, expr string) (cronSchedule, error) {
	minute, _, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("the cron schedule %q has a minute field: %w", expr, err)
	}
	hour, _, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("the cron schedule %q has an hour field: %w", expr, err)
	}
	dom, domStar, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("the cron schedule %q has a day-of-month field: %w", expr, err)
	}
	month, _, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("the cron schedule %q has a month field: %w", expr, err)
	}
	dow, dowStar, err := parseCronField(fields[4], 0, 7, true)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("the cron schedule %q has a day-of-week field: %w", expr, err)
	}
	return cronSchedule{
		expr:    expr,
		minute:  minute,
		hour:    hour,
		dom:     dom,
		month:   month,
		dow:     dow,
		domStar: domStar,
		dowStar: dowStar,
	}, nil
}

// cronField is the set of values one cron field accepts.
type cronField map[int]bool

func (f cronField) has(value int) bool {
	return f[value]
}

// parseCronField reads one cron field and reports whether it was a star.
//
// The supported forms are a number, *, a range, and a step after any of
// them. A step without a range runs from its number to the field's
// maximum. The day-of-week field accepts 7 as Sunday and folds it onto 0.
func parseCronField(text string, min, max int, sundaySeven bool) (cronField, bool, error) {
	values := cronField{}
	if text == "*" {
		for value := min; value <= max; value++ {
			values[normalizeCronValue(value, sundaySeven)] = true
		}
		return values, true, nil
	}
	for _, item := range strings.Split(text, ",") {
		if item == "" {
			return nil, false, fmt.Errorf("the list %q has an empty item", text)
		}
		if err := parseCronItem(item, min, max, sundaySeven, values); err != nil {
			return nil, false, err
		}
	}
	return values, false, nil
}

// parseCronItem reads one comma-separated item of a cron field.
func parseCronItem(item string, min, max int, sundaySeven bool, values cronField) error {
	base := item
	step := 1
	hasStep := false
	if slash := strings.IndexByte(item, '/'); slash >= 0 {
		base = item[:slash]
		n, err := strconv.Atoi(item[slash+1:])
		if err != nil || n <= 0 {
			return fmt.Errorf("the step in %q is not a positive number", item)
		}
		step = n
		hasStep = true
	}
	var start, end int
	switch {
	case base == "*":
		start, end = min, max
	case strings.Contains(base, "-"):
		first, last, _ := strings.Cut(base, "-")
		var err error
		start, err = strconv.Atoi(first)
		if err != nil {
			return fmt.Errorf("%q is not a number", first)
		}
		end, err = strconv.Atoi(last)
		if err != nil {
			return fmt.Errorf("%q is not a number", last)
		}
	default:
		value, err := strconv.Atoi(base)
		if err != nil {
			return fmt.Errorf("%q is not a number", base)
		}
		start, end = value, value
		if hasStep {
			// A step without a range runs from its number to the
			// field's maximum, the way cron's "5/15" does.
			end = max
		}
	}
	if start < min || start > max || end < min || end > max || start > end {
		return fmt.Errorf("%q is outside %d-%d", item, min, max)
	}
	for value := start; value <= end; value += step {
		values[normalizeCronValue(value, sundaySeven)] = true
	}
	return nil
}

// normalizeCronValue folds Sunday's other spelling onto the zero
// time.Weekday names.
func normalizeCronValue(value int, sundaySeven bool) int {
	if sundaySeven && value == 7 {
		return 0
	}
	return value
}
