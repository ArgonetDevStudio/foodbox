package domain

import "time"

const (
	DenisDeliLunchPlan = "데니스델리 🥗"
	EatingOutLunchPlan = "외식 🍽"
)

// LunchPlan is the single source of the Wednesday rule shared by Slack and the
// public menu API. A valid Wednesday menu is replaced by Denis Deli, or by
// eating out on the month's last Wednesday; invalid menus and other weekdays
// keep their lunchbox menu. The date is a calendar date, so no timezone applies.
func LunchPlan(date LocalDate, valid bool) (string, bool) {
	if !valid || date.Time(time.UTC).Weekday() != time.Wednesday {
		return "", false
	}
	lastDay := time.Date(date.Year, time.Month(date.Month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if lastDay-date.Day < 7 {
		return EatingOutLunchPlan, true
	}
	return DenisDeliLunchPlan, true
}
