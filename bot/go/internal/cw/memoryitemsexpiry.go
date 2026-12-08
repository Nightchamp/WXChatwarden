// Memory items (v3.214): when a plan stops being current. The date comes from
// time words in the plan's own message, read relative to when it was sent;
// the model never sets it. A plan with no time word, or one that recurs
// ("以后", "每周"), has no end date.
package cw

import (
	"time"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	v3214RecurringRe = pyre.MustCompile(`以后|往后|今后|每天|每晚|每周|每星期|每个?礼拜|每个?月|每年|每次|每逢|长期|一直`)
	v3214MonthDayRe  = pyre.MustCompile(`(\d{1,2})月(\d{1,2})[日号]`)
	v3214DayNumRe    = pyre.MustCompile(`(?:^|[^\d月])(\d{1,2})号(?!线|楼|位|码|机|房|床|门|口|球|车)`)
	v3214WeekdayRe   = pyre.MustCompile(`(下下|下个?|这个?|本)?(?:周|星期|礼拜)([一二三四五六日天])`)
	v3214WeekendRe   = pyre.MustCompile(`(下下|下个?|这个?|本)?周末`)
	v3214NextWeekRe  = pyre.MustCompile(`下下(?:周|星期|个?礼拜)|下(?:个)?(?:周|星期|礼拜)`)
	v3214RelDayRe    = pyre.MustCompile(`大后天|后天|明天|明晚|明早|明儿|今天|今晚|今早|今儿|今夜`)
	v3214MonthEndRe  = pyre.MustCompile(`下个?月底|月底|下个?月|年底`)
)

var v3214WeekdayNum = map[string]int{"一": 1, "二": 2, "三": 3, "四": 4, "五": 5, "六": 6, "日": 7, "天": 7}

func v3214EndOfDay(ts float64) float64 {
	d := time.Unix(int64(ts), 0).Local()
	end := time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 0, time.Local)
	return float64(end.Unix())
}

func v3214Day(base time.Time, addDays int) time.Time {
	return time.Date(base.Year(), base.Month(), base.Day()+addDays, 12, 0, 0, 0, time.Local)
}

// v3214Weekday is Monday=1 .. Sunday=7.
func v3214Weekday(t time.Time) int {
	if wd := int(t.Weekday()); wd != 0 {
		return wd
	}
	return 7
}

// v3214PlanDate returns the latest date a message's time words point at
// (noon local time), or false when it names none or describes a recurring
// arrangement.
func v3214PlanDate(text string, sent float64) (float64, bool) {
	value := pystr.Strip(text)
	if value == "" || v3214RecurringRe.Has(value) {
		return 0, false
	}
	base := time.Unix(int64(sent), 0).Local()
	var best time.Time
	take := func(t time.Time) {
		if t.After(best) {
			best = t
		}
	}
	for _, m := range v3214RelDayRe.FindIter(value) {
		switch m.Group(0) {
		case "今天", "今晚", "今早", "今儿", "今夜":
			take(v3214Day(base, 0))
		case "明天", "明晚", "明早", "明儿":
			take(v3214Day(base, 1))
		case "后天":
			take(v3214Day(base, 2))
		case "大后天":
			take(v3214Day(base, 3))
		}
	}
	today := v3214Weekday(base)
	weekStart := v3214Day(base, 1-today) // this Monday
	weeksFor := func(prefix string) int {
		switch {
		case prefix == "下下":
			return 2
		case pystr.HasAnyPrefix(prefix, "下"):
			return 1
		}
		return 0
	}
	for _, m := range v3214WeekdayRe.FindIter(value) {
		wd := v3214WeekdayNum[m.Group(2)]
		weeks := weeksFor(m.Group(1))
		d := weekStart.AddDate(0, 0, 7*weeks+wd-1)
		// A bare "周一" said on a Saturday means the coming Monday.
		if weeks == 0 && m.Group(1) == "" && wd < today {
			d = d.AddDate(0, 0, 7)
		}
		take(d)
	}
	for _, m := range v3214WeekendRe.FindIter(value) {
		take(weekStart.AddDate(0, 0, 7*weeksFor(m.Group(1))+6))
	}
	if !v3214WeekdayRe.Has(value) && !v3214WeekendRe.Has(value) {
		for _, m := range v3214NextWeekRe.FindIter(value) {
			weeks := 1
			if pystr.HasAnyPrefix(m.Group(0), "下下") {
				weeks = 2
			}
			take(weekStart.AddDate(0, 0, 7*weeks+6))
		}
	}
	for _, m := range v3214MonthEndRe.FindIter(value) {
		switch m.Group(0) {
		case "月底":
			take(time.Date(base.Year(), base.Month()+1, 0, 12, 0, 0, 0, time.Local))
		case "年底":
			take(time.Date(base.Year(), 12, 31, 12, 0, 0, 0, time.Local))
		default: // 下月 / 下个月 / 下月底 / 下个月底
			take(time.Date(base.Year(), base.Month()+2, 0, 12, 0, 0, 0, time.Local))
		}
	}
	for _, m := range v3214MonthDayRe.FindIter(value) {
		month, _ := pystr.Atoi(m.Group(1))
		day, _ := pystr.Atoi(m.Group(2))
		if month < 1 || month > 12 || day < 1 || day > 31 {
			continue
		}
		d := time.Date(base.Year(), time.Month(month), day, 12, 0, 0, 0, time.Local)
		if d.Month() != time.Month(month) {
			continue // 2月30号
		}
		// Two months back or more is a date in the coming year.
		if base.Sub(d) > 60*24*time.Hour {
			d = d.AddDate(1, 0, 0)
		}
		take(d)
	}
	if !v3214MonthDayRe.Has(value) {
		for _, m := range v3214DayNumRe.FindIter(value) {
			day, _ := pystr.Atoi(m.Group(1))
			if day < 1 || day > 31 {
				continue
			}
			d := time.Date(base.Year(), base.Month(), day, 12, 0, 0, 0, time.Local)
			if d.Month() != base.Month() {
				continue
			}
			if d.Before(v3214Day(base, 0)) {
				d = time.Date(base.Year(), base.Month()+1, day, 12, 0, 0, 0, time.Local)
				if d.Day() != day {
					continue
				}
			}
			take(d)
		}
	}
	if best.IsZero() {
		return 0, false
	}
	return float64(best.Unix()), true
}

// v3214ItemDates gives a plan the end of the latest day its cited messages
// name, each read relative to when it was sent. The model's own wording is
// never read, and a recurring arrangement in any cited message means no end.
// An event stays recent for v3214EventDays after the day it was reported.
func v3214ItemDates(kind string, cited []v3214Line) (subjectAt, until float64) {
	if len(cited) == 0 {
		return 0, 0
	}
	switch kind {
	case "plan":
		best := 0.0
		for _, l := range cited {
			if v3214RecurringRe.Has(l.Content) {
				return 0, 0
			}
			if d, ok := v3214PlanDate(l.Content, l.Created); ok && d > best {
				best = d
			}
		}
		if best == 0 {
			return 0, 0
		}
		return best, v3214EndOfDay(best)
	case "event":
		at := cited[0].Created
		return at, v3214EndOfDay(at) + v3214EventDays*86400
	}
	return 0, 0
}
