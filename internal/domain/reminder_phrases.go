package domain

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The reminder phrases Slack's /remind and reminders.add understand: a
// relative span ("in 15 minutes"), tomorrow, a date, a weekday, a recurrence
// ("every Thursday", "every day at 9am"), a month and day, or a time today.
// Each pattern's first group is the reminder text before the phrase.
var remindInPattern = regexp.MustCompile(`(?i)^(.*?)\s+in\s+(a|an|[1-9][0-9]*)\s+(minute|minutes|hour|hours|day|days|week|weeks|month|months|year|years)$`)
var remindDayPattern = regexp.MustCompile(`(?i)^(.*?)\s+(tomorrow|next\s+week)(?:\s+at\s+(.+))?$`)
var remindDatePattern = regexp.MustCompile(`(?i)^(.*?)\s+on\s+([0-9]{4}-[0-9]{2}-[0-9]{2})(?:\s+at\s+(.+))?$`)
var remindWeekdayPattern = regexp.MustCompile(`(?i)^(.*?)\s+every\s+(sunday|monday|tuesday|wednesday|thursday|friday|saturday)(?:\s+at\s+(.+))?$`)
var remindRecurringPattern = regexp.MustCompile(`(?i)^(.*?)\s+every\s+(day|week|month|year)(?:\s+at\s+(.+))?$`)
var remindOnWeekdayPattern = regexp.MustCompile(`(?i)^(.*?)\s+(on|next)\s+(sunday|monday|tuesday|wednesday|thursday|friday|saturday)(?:\s+at\s+(.+))?$`)
var remindOnMonthDayPattern = regexp.MustCompile(`(?i)^(.*?)\s+on\s+(january|february|march|april|may|june|july|august|september|october|november|december|jan|feb|mar|apr|jun|jul|aug|sept?|oct|nov|dec)\s+([0-9]{1,2})(?:\s+at\s+(.+))?$`)
var remindTodayPattern = regexp.MustCompile(`(?i)^(.*?)\s+at\s+(.+)$`)

// ReminderOccurrence is when a reminder phrase first comes due and how it
// recurs. Anchor positions a recurring series: the delivery worker steps from
// it (AdvanceReminder), so it is stored apart from Due. The two differ when
// the first occurrence was clamped: "every month" set on the 31st after its
// time has passed first falls on the next month's last day, while the series
// keeps the 31st. For a one-time reminder Anchor is Due.
type ReminderOccurrence struct {
	Due        time.Time
	Recurrence ReminderRecurrence
	Anchor     time.Time
}

func once(due time.Time) ReminderOccurrence {
	return ReminderOccurrence{Due: due, Recurrence: ReminderOnce, Anchor: due}
}

// ParseReminderExpression reads "<text> <when>" - the text of a reminder
// followed by one of the phrases above - in the member's zone. It is shared by
// the first-party /remind command and the Web API's reminders.add, which used
// to accept only a number and answered cannot_parse to every phrase Slack
// documents.
func ParseReminderExpression(expression string, now time.Time, location *time.Location) (string, ReminderOccurrence, error) {
	return ParseReminderExpressionAt(expression, now, location, DefaultReminderClock)
}

// ParseReminderExpressionAt is ParseReminderExpression with the time of day a
// reminder set for a day ("tomorrow", "every Tuesday", "on March 3") is
// delivered at: the member's "Set a default time for reminder notifications"
// preference (ReminderDefaultClock), which Slack's "Set a reminder" defaults
// to 9 a.m. in the member's time zone.
func ParseReminderExpressionAt(expression string, now time.Time, location *time.Location, clock ReminderClock) (string, ReminderOccurrence, error) {
	localNow := now.In(location)
	if match := remindInPattern.FindStringSubmatch(expression); match != nil {
		// "a" and "an" are the spoken form of one: "in an hour" means "in 1 hour".
		count := 1
		if quantity := strings.ToLower(match[2]); quantity != "a" && quantity != "an" {
			var err error
			count, err = strconv.Atoi(quantity)
			if err != nil {
				return "", ReminderOccurrence{}, ErrInvalidReminderRequest
			}
		}
		unit := strings.ToLower(match[3])
		// A month and a year are calendar steps, not fixed spans: "in 2 months"
		// keeps the wall-clock time of day and lands on the same day-of-month two
		// months on, or on the target month's last day when it is shorter, so
		// "in a month" on January 31st is February 28th (29th in a leap year)
		// rather than AddDate's March 3rd, as "every month" clamps
		// (AdvanceReminder). The fixed units stay an absolute duration.
		var unitDuration time.Duration
		switch strings.TrimSuffix(unit, "s") {
		case "month", "year":
			// Bound calendar arithmetic before multiplying or constructing a
			// time outside the four-digit years supported by the wire format.
			months := (9999-localNow.Year())*12 + 12 - int(localNow.Month())
			step := 1
			if strings.HasPrefix(unit, "year") {
				step = 12
			}
			if count > months/step {
				return "", ReminderOccurrence{}, ErrInvalidReminderRequest
			}
			return strings.TrimSpace(match[1]), once(AddCalendarMonths(localNow, count*step)), nil
		case "minute":
			unitDuration = time.Minute
		case "hour":
			unitDuration = time.Hour
		case "day":
			unitDuration = 24 * time.Hour
		case "week":
			unitDuration = 7 * 24 * time.Hour
		}
		if unitDuration == 0 || int64(count) > int64((1<<63-1)/unitDuration) {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		return strings.TrimSpace(match[1]), once(now.Add(time.Duration(count) * unitDuration)), nil
	}
	if match := remindDayPattern.FindStringSubmatch(expression); match != nil {
		hour, minute, err := parseReminderClock(match[3], clock.Hour, clock.Minute)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		days := 1
		if !strings.EqualFold(match[2], "tomorrow") {
			days = DaysToNextMonday(localNow)
		}
		day := localNow.AddDate(0, 0, days)
		due, err := reminderLocalTime(day.Year(), day.Month(), day.Day(), hour, minute, location)
		return strings.TrimSpace(match[1]), once(due), err
	}
	if match := remindDatePattern.FindStringSubmatch(expression); match != nil {
		date, err := time.ParseInLocation("2006-01-02", match[2], location)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		hour, minute, err := parseReminderClock(match[3], clock.Hour, clock.Minute)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		due, err := reminderLocalTime(date.Year(), date.Month(), date.Day(), hour, minute, location)
		return strings.TrimSpace(match[1]), once(due), err
	}
	if match := remindWeekdayPattern.FindStringSubmatch(expression); match != nil {
		hour, minute, err := parseReminderClock(match[3], clock.Hour, clock.Minute)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		due, err := comingWeekday(match[2], hour, minute, localNow, now, location)
		if err != nil {
			return "", ReminderOccurrence{}, err
		}
		return strings.TrimSpace(match[1]), ReminderOccurrence{Due: due, Recurrence: ReminderWeekly, Anchor: due}, nil
	}
	if match := remindRecurringPattern.FindStringSubmatch(expression); match != nil {
		hour, minute, err := parseReminderClock(match[3], clock.Hour, clock.Minute)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		recurrence := map[string]ReminderRecurrence{
			"day": ReminderDaily, "week": ReminderWeekly,
			"month": ReminderMonthly, "year": ReminderYearly,
		}[strings.ToLower(match[2])]
		// Today at the named time positions the series: its day-of-month (and
		// for yearly its month) is the day the reminder recurs on. When that
		// time has passed, the first occurrence is the series' next one, which
		// in a shorter month is clamped to the month's last day. The anchor
		// stays today, so "every month" set on October 31st falls on November
		// 30th and then December 31st rather than settling on the 1st or 30th.
		anchor, err := reminderLocalTime(localNow.Year(), localNow.Month(), localNow.Day(), hour, minute, location)
		if err != nil {
			return "", ReminderOccurrence{}, err
		}
		due := anchor
		for !due.After(now) {
			due = AdvanceReminder(recurrence, nil, anchor, due, location)
		}
		return strings.TrimSpace(match[1]), ReminderOccurrence{Due: due, Recurrence: recurrence, Anchor: anchor}, nil
	}
	if match := remindOnWeekdayPattern.FindStringSubmatch(expression); match != nil {
		// "on friday" is a single occurrence on the coming Friday, distinct from
		// "every friday". It shares the coming-weekday resolution with the
		// recurring form but records no recurrence.
		hour, minute, err := parseReminderClock(match[4], clock.Hour, clock.Minute)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		// "Next" excludes today, even when today's clock time is still ahead.
		if strings.EqualFold(match[2], "next") {
			localNow = localNow.AddDate(0, 0, 1)
		}
		due, err := comingWeekday(match[3], hour, minute, localNow, now, location)
		if err != nil {
			return "", ReminderOccurrence{}, err
		}
		return strings.TrimSpace(match[1]), once(due), nil
	}
	if match := remindOnMonthDayPattern.FindStringSubmatch(expression); match != nil {
		// "on July 4" is a single occurrence on the next such date: this year if it
		// is still ahead, otherwise the next. An impossible day for the month —
		// "on February 30" — is rejected rather than rolled into March.
		month := monthByName(match[2])
		day, _ := strconv.Atoi(match[3])
		hour, minute, err := parseReminderClock(match[4], clock.Hour, clock.Minute)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		due, err := reminderLocalTime(localNow.Year(), month, day, hour, minute, location)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		if !due.After(now) {
			due, err = reminderLocalTime(localNow.Year()+1, month, day, hour, minute, location)
			if err != nil {
				return "", ReminderOccurrence{}, ErrInvalidReminderRequest
			}
		}
		return strings.TrimSpace(match[1]), once(due), nil
	}
	if match := remindTodayPattern.FindStringSubmatch(expression); match != nil {
		hour, minute, err := parseReminderClock(match[2], 0, 0)
		if err != nil {
			return "", ReminderOccurrence{}, ErrInvalidReminderRequest
		}
		due, err := reminderLocalTime(localNow.Year(), localNow.Month(), localNow.Day(), hour, minute, location)
		if err != nil || !due.After(now) {
			return "", ReminderOccurrence{}, ErrReminderTimeInPast
		}
		return strings.TrimSpace(match[1]), once(due), nil
	}
	return "", ReminderOccurrence{}, ErrInvalidReminderRequest
}

// comingWeekday resolves the next occurrence of a named weekday at the given
// clock time, rolling to the following week when this week's time has already
// passed. Both "every <weekday>" and "on <weekday>" position their first
// delivery this way.
func comingWeekday(name string, hour, minute int, localNow, now time.Time, location *time.Location) (time.Time, error) {
	weekday, ok := ParseReminderWeekday(name)
	if !ok {
		return time.Time{}, ErrInvalidReminderRequest
	}
	days := (int(weekday) - int(localNow.Weekday()) + 7) % 7
	date := localNow.AddDate(0, 0, days)
	due, err := reminderLocalTime(date.Year(), date.Month(), date.Day(), hour, minute, location)
	if err != nil {
		return time.Time{}, err
	}
	if !due.After(now) {
		date = date.AddDate(0, 0, 7)
		due, err = reminderLocalTime(date.Year(), date.Month(), date.Day(), hour, minute, location)
	}
	return due, err
}

// monthByName maps a full or abbreviated month name to its time.Month. The
// pattern only hands it a name it already matched, so the zero return is
// unreachable and exists to keep the switch total.
func monthByName(name string) time.Month {
	switch strings.ToLower(name) {
	case "january", "jan":
		return time.January
	case "february", "feb":
		return time.February
	case "march", "mar":
		return time.March
	case "april", "apr":
		return time.April
	case "may":
		return time.May
	case "june", "jun":
		return time.June
	case "july", "jul":
		return time.July
	case "august", "aug":
		return time.August
	case "september", "sep", "sept":
		return time.September
	case "october", "oct":
		return time.October
	case "november", "nov":
		return time.November
	case "december", "dec":
		return time.December
	}
	return time.Month(0)
}

func parseReminderClock(value string, defaultHour, defaultMinute int) (int, int, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return defaultHour, defaultMinute, nil
	}
	for _, layout := range []string{"15:04", "3pm", "3:04pm", "3 pm", "3:04 pm"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.Hour(), parsed.Minute(), nil
		}
	}
	return 0, 0, ErrInvalidReminderRequest
}

func reminderLocalTime(year int, month time.Month, day, hour, minute int, location *time.Location) (time.Time, error) {
	value := time.Date(year, month, day, hour, minute, 0, 0, location)
	local := value.In(location)
	if local.Year() != year || local.Month() != month || local.Day() != day || local.Hour() != hour || local.Minute() != minute {
		return time.Time{}, ErrInvalidReminderRequest
	}
	return value, nil
}

// ParseReminderTime reads a reminders.add `time` phrase on its own ("in 15
// minutes", "tomorrow at 9am", "every Thursday"). The phrase patterns expect
// reminder text before them, so a placeholder stands in for it; a phrase that
// leaves anything of its own in the text position is not one the grammar
// reads.
func ParseReminderTime(phrase string, now time.Time, location *time.Location) (ReminderOccurrence, error) {
	return ParseReminderTimeAt(phrase, now, location, DefaultReminderClock)
}

// ParseReminderTimeAt is ParseReminderTime at the member's default clock.
func ParseReminderTimeAt(phrase string, now time.Time, location *time.Location, clock ReminderClock) (ReminderOccurrence, error) {
	const placeholder = "reminder"
	phrase = strings.TrimSpace(phrase)
	if phrase == "" {
		return ReminderOccurrence{}, ErrInvalidReminderRequest
	}
	text, occurrence, err := ParseReminderExpressionAt(placeholder+" "+phrase, now, location, clock)
	if err != nil {
		return ReminderOccurrence{}, err
	}
	if text != placeholder {
		return ReminderOccurrence{}, ErrInvalidReminderRequest
	}
	return occurrence, nil
}
