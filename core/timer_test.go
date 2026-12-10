package core

import (
	"testing"
	"time"
)

func timerNext(t *testing.T, schedule string, after time.Time) time.Time {
	t.Helper()
	parsed, err := parseTimerSchedule(schedule)
	if err != nil {
		t.Fatalf("parsing %q: %v", schedule, err)
	}
	next, err := parsed.next(after)
	if err != nil {
		t.Fatalf("next after %s: %v", after, err)
	}
	return next
}

func TestTimerScheduleReadsADuration(t *testing.T) {
	after := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if got, want := timerNext(t, "5m", after), after.Add(5*time.Minute); !got.Equal(want) {
		t.Errorf("the next fire is %s, want %s", got, want)
	}
	if got, want := timerNext(t, "1h30m", after), after.Add(90*time.Minute); !got.Equal(want) {
		t.Errorf("the next fire is %s, want %s", got, want)
	}
}

func TestTimerScheduleRefusesWhatIsNotASchedule(t *testing.T) {
	for _, schedule := range []string{
		"",
		"0s",
		"500ms",
		"-5m",
		"5",
		"* * * *",
		"0 0 * * * *",
		"@daily",
	} {
		if _, err := parseTimerSchedule(schedule); err == nil {
			t.Errorf("the schedule %q was accepted, want a refusal", schedule)
		}
	}
}

func TestTimerCronNextFiresOnTheNextMatchingMinute(t *testing.T) {
	after := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC)
	for _, tc := range []struct {
		schedule string
		want     time.Time
	}{
		{"*/5 * * * *", time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)},
		{"5/15 * * * *", time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)},
		{"1,3,5-7/2 * * * *", time.Date(2026, 12, 1, 12, 1, 0, 0, time.UTC)},
	} {
		if got := timerNext(t, tc.schedule, after); !got.Equal(tc.want) {
			t.Errorf("%q fires at %s, want %s", tc.schedule, got, tc.want)
		}
	}
}

func TestTimerCronNextHonorsTheDayFields(t *testing.T) {
	// 2026-12-01 is a Tuesday. The weekday range takes the next weekday
	// morning, and the day-of-month field skips a month boundary.
	after := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if got, want := timerNext(t, "0 9 * * 1-5", after), time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("the weekday schedule fires at %s, want %s", got, want)
	}
	if got, want := timerNext(t, "0 9 1 * *", after), time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("the month schedule fires at %s, want %s", got, want)
	}
	if got, want := timerNext(t, "0 0 29 2 *", after), time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("the leap-day schedule fires at %s, want %s", got, want)
	}
	if got, want := timerNext(t, "0 0 * * 7", after), time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("the Sunday-7 schedule fires at %s, want %s", got, want)
	}
}

func TestTimerCronNextCombinesRestrictedDayFieldsWithOr(t *testing.T) {
	// The first of the month and every Monday are both restricted, so
	// the earlier one wins: Monday, 2026-12-07.
	after := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	if got, want := timerNext(t, "0 0 1 * 1", after), time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("the combined day fields fire at %s, want %s", got, want)
	}
}

func TestTimerCronRefusesAFieldOutsideItsRange(t *testing.T) {
	for _, schedule := range []string{
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 13 *",
		"* * * * 8",
		"*/0 * * * *",
		"1-5/0 * * * *",
		"5-1 * * * *",
	} {
		if _, err := parseTimerSchedule(schedule); err == nil {
			t.Errorf("the schedule %q was accepted, want a refusal", schedule)
		}
	}
}

func TestTimerCronRefusesADateThatNeverArrives(t *testing.T) {
	parsed, err := parseTimerSchedule("0 0 30 2 *")
	if err != nil {
		t.Fatalf("parsing the schedule: %v", err)
	}
	if _, err := parsed.next(time.Now()); err == nil {
		t.Error("the schedule for 30 February was accepted, want a refusal")
	}
}

func TestTheTimerFeedValidatesItsScheduleScope(t *testing.T) {
	feed := TimerFeed()
	for _, schedule := range []string{"5m", "*/5 * * * *"} {
		if err := feed.ValidateScope(map[string]string{"schedule": schedule}); err != nil {
			t.Errorf("the schedule %q was refused: %v", schedule, err)
		}
	}
	for _, schedule := range []string{"", "0s", "0 0 30 2 *"} {
		if err := feed.ValidateScope(map[string]string{"schedule": schedule}); err == nil {
			t.Errorf("the schedule %q was accepted, want a refusal", schedule)
		}
	}
}
