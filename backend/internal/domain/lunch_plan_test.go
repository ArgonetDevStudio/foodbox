package domain

import "testing"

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
			got, ok := LunchPlan(test.date, test.valid)
			if got != test.want || ok != test.wantOK {
				t.Fatalf("LunchPlan(%s, %v) = %q, %v; want %q, %v", test.date, test.valid, got, ok, test.want, test.wantOK)
			}
		})
	}
}
