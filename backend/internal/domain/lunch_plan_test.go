package domain

import (
	"testing"
	"time"
)

func TestLunchPlan(t *testing.T) {
	tests := []struct {
		name   string
		date   LocalDate
		valid  bool
		want   string
		wantOK bool
	}{
		{name: "ordinary Wednesday", date: LocalDate{Year: 2026, Month: 12, Day: 9}, valid: true, want: DenisDeliLunchPlan, wantOK: true},
		{name: "fourth of five Wednesdays", date: LocalDate{Year: 2026, Month: 12, Day: 23}, valid: true, want: DenisDeliLunchPlan, wantOK: true},
		{name: "fifth Wednesday is last", date: LocalDate{Year: 2026, Month: 12, Day: 30}, valid: true, want: EatingOutLunchPlan, wantOK: true},
		{name: "fourth of four Wednesdays is last", date: LocalDate{Year: 2026, Month: 2, Day: 25}, valid: true, want: EatingOutLunchPlan, wantOK: true},
		{name: "third of four Wednesdays", date: LocalDate{Year: 2026, Month: 2, Day: 18}, valid: true, want: DenisDeliLunchPlan, wantOK: true},
		{name: "Wednesday eight days before a 30-day month ends", date: LocalDate{Year: 2025, Month: 4, Day: 23}, valid: true, want: DenisDeliLunchPlan, wantOK: true},
		{name: "Wednesday on month's last day", date: LocalDate{Year: 2025, Month: 4, Day: 30}, valid: true, want: EatingOutLunchPlan, wantOK: true},
		{name: "leap-year last Wednesday", date: LocalDate{Year: 2024, Month: 2, Day: 28}, valid: true, want: EatingOutLunchPlan, wantOK: true},
		{name: "invalid ordinary Wednesday", date: LocalDate{Year: 2026, Month: 12, Day: 9}, valid: false},
		{name: "invalid last Wednesday", date: LocalDate{Year: 2026, Month: 12, Day: 30}, valid: false},
		{name: "Thursday on month's last day", date: LocalDate{Year: 2026, Month: 12, Day: 31}, valid: true},
		{name: "Tuesday", date: LocalDate{Year: 2026, Month: 12, Day: 1}, valid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := LunchPlan(test.date, test.valid, LunchCalendar{})
			if got != test.want || ok != test.wantOK {
				t.Fatalf("LunchPlan(%s, %v) = %q, %v; want %q, %v", test.date, test.valid, got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestLunchPlanWithoutEventsMatchesLastWednesdayRule(t *testing.T) {
	empty := NewLunchCalendar(nil, nil)
	for date := (LocalDate{Year: 2024, Month: 1, Day: 1}).Time(time.UTC); date.Year() <= 2026; date = date.AddDate(0, 0, 1) {
		local := FromTime(date)
		want, wantOK := "", false
		if date.Weekday() == time.Wednesday {
			want, wantOK = DenisDeliLunchPlan, true
			if date.AddDate(0, 0, 7).Month() != date.Month() {
				want = EatingOutLunchPlan
			}
		}
		for _, calendar := range []LunchCalendar{{}, empty} {
			got, ok := LunchPlan(local, true, calendar)
			if got != want || ok != wantOK {
				t.Fatalf("LunchPlan(%s) = %q, %v; want %q, %v", local, got, ok, want, wantOK)
			}
		}
	}
}

func TestLunchPlanWithEventsAndHolidays(t *testing.T) {
	december := func(day int) LocalDate { return LocalDate{Year: 2026, Month: 12, Day: day} }
	companyEvent := func(day int, title string) Event {
		return Event{Date: december(day), Title: title}
	}
	holiday := func(day int) Menu { return NewMenu(december(day), []string{"holiday"}) }

	tests := []struct {
		name   string
		menus  []Menu
		events []Event
		want   map[int]string
	}{
		{
			name:   "event moves eating out back one week",
			events: []Event{companyEvent(30, "December Table")},
			want: map[int]string{
				2: DenisDeliLunchPlan, 9: DenisDeliLunchPlan, 16: DenisDeliLunchPlan,
				23: EatingOutLunchPlan, 30: "December Table",
			},
		},
		{
			name:   "two blocked Wednesdays move eating out back two weeks",
			events: []Event{companyEvent(23, "Year End"), companyEvent(30, "December Table")},
			want: map[int]string{
				9: DenisDeliLunchPlan, 16: EatingOutLunchPlan, 23: "Year End", 30: "December Table",
			},
		},
		{
			name:   "event on another weekday shows its title",
			events: []Event{companyEvent(31, "Closing Lunch")},
			want:   map[int]string{29: "", 30: EatingOutLunchPlan, 31: "Closing Lunch"},
		},
		{
			name:   "event title is returned unescaped",
			events: []Event{companyEvent(31, "<!channel> A & B")},
			want:   map[int]string{31: "<!channel> A & B"},
		},
		{
			name:  "holiday on last Wednesday moves eating out back one week",
			menus: []Menu{holiday(30)},
			want:  map[int]string{16: DenisDeliLunchPlan, 23: EatingOutLunchPlan},
		},
		{
			name:   "holiday and event move eating out back two weeks",
			menus:  []Menu{holiday(30)},
			events: []Event{companyEvent(23, "Year End")},
			want:   map[int]string{9: DenisDeliLunchPlan, 16: EatingOutLunchPlan, 23: "Year End"},
		},
		{
			name:  "missing record on last Wednesday does not move eating out",
			menus: []Menu{NewMenu(december(23), []string{"a", "b", "c"})},
			want:  map[int]string{23: DenisDeliLunchPlan, 30: EatingOutLunchPlan},
		},
		{
			name:  "valid record replaces an earlier invalid one",
			menus: []Menu{holiday(30), NewMenu(december(30), []string{"a", "b", "c"})},
			want:  map[int]string{23: DenisDeliLunchPlan, 30: EatingOutLunchPlan},
		},
		{
			name: "every Wednesday blocked leaves no eating out",
			events: []Event{
				companyEvent(2, "One"), companyEvent(9, "Two"), companyEvent(16, "Three"),
				companyEvent(23, "Four"), companyEvent(30, "Five"),
			},
			want: map[int]string{2: "One", 30: "Five"},
		},
		{
			name:   "later event on the same date wins",
			events: []Event{companyEvent(30, "Draft"), companyEvent(30, "December Table")},
			want:   map[int]string{23: EatingOutLunchPlan, 30: "December Table"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calendar := NewLunchCalendar(test.menus, test.events)
			for day, want := range test.want {
				got, ok := LunchPlan(december(day), true, calendar)
				if got != want || ok != (want != "") {
					t.Fatalf("LunchPlan(%s) = %q, %v; want %q", december(day), got, ok, want)
				}
			}
		})
	}
}

func TestLunchPlanInvalidMenuIgnoresEvents(t *testing.T) {
	date := LocalDate{Year: 2026, Month: 12, Day: 30}
	calendar := NewLunchCalendar(nil, []Event{{Date: date, Title: "December Table"}})
	if got, ok := LunchPlan(date, false, calendar); ok || got != "" {
		t.Fatalf("LunchPlan(invalid) = %q, %v; want no plan", got, ok)
	}
	if title, ok := calendar.EventTitle(date); !ok || title != "December Table" {
		t.Fatalf("EventTitle() = %q, %v; want December Table", title, ok)
	}
}
