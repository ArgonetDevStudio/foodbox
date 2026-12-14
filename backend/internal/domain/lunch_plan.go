package domain

import "time"

const (
	DenisDeliLunchPlan = "데니스델리 🥗"
	EatingOutLunchPlan = "외식 🍽"
)

// LunchCalendar indexes the stored facts that can move or replace a lunch
// plan: company events and invalid (holiday) menu records. The zero value is
// an empty calendar.
type LunchCalendar struct {
	eventTitles  map[LocalDate]string
	invalidMenus map[LocalDate]struct{}
}

// NewLunchCalendar indexes menus and events. A later event on the same date
// replaces an earlier one.
func NewLunchCalendar(menus []Menu, events []Event) LunchCalendar {
	calendar := LunchCalendar{
		eventTitles:  make(map[LocalDate]string),
		invalidMenus: make(map[LocalDate]struct{}),
	}
	for _, menu := range menus {
		if menu.Valid {
			delete(calendar.invalidMenus, menu.Date)
		} else {
			calendar.invalidMenus[menu.Date] = struct{}{}
		}
	}
	for _, event := range events {
		calendar.eventTitles[event.Date] = event.Title
	}
	return calendar
}

// EventTitle returns the title of the event on date.
func (c LunchCalendar) EventTitle(date LocalDate) (string, bool) {
	title, ok := c.eventTitles[date]
	return title, ok
}

func (c LunchCalendar) blocksEatingOut(date LocalDate) bool {
	if _, ok := c.eventTitles[date]; ok {
		return true
	}
	_, invalid := c.invalidMenus[date]
	return invalid
}

// LunchPlan is the single source of the lunch replacement rule shared by Slack
// and the public menu API. Invalid menus never get a plan. An event replaces
// the menu with its title on any weekday. Otherwise a Wednesday is replaced by
// eating out on the month's eating-out Wednesday and by Denis Deli on the
// others. The date is a calendar date, so no timezone applies.
func LunchPlan(date LocalDate, valid bool, calendar LunchCalendar) (string, bool) {
	if !valid {
		return "", false
	}
	if title, ok := calendar.EventTitle(date); ok {
		return title, true
	}
	if date.Time(time.UTC).Weekday() != time.Wednesday {
		return "", false
	}
	if eatingOut, ok := calendar.eatingOutWednesday(date.Year, date.Month); ok && eatingOut == date {
		return EatingOutLunchPlan, true
	}
	return DenisDeliLunchPlan, true
}

// eatingOutWednesday starts at the month's last Wednesday and moves back a
// week while that Wednesday is taken by an event or a holiday (an invalid
// menu record). A Wednesday without a menu record is not blocked.
func (c LunchCalendar) eatingOutWednesday(year, month int) (LocalDate, bool) {
	last := time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC)
	daysAfterWednesday := (int(last.Weekday()) - int(time.Wednesday) + 7) % 7
	for day := last.Day() - daysAfterWednesday; day >= 1; day -= 7 {
		candidate := LocalDate{Year: year, Month: month, Day: day}
		if !c.blocksEatingOut(candidate) {
			return candidate, true
		}
	}
	return LocalDate{}, false
}
