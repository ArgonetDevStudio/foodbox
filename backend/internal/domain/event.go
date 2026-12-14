package domain

// Event is a company event that takes the place of lunch on its date. Date
// uses the legacy [year, month, day] JSON representation.
type Event struct {
	Date  LocalDate `json:"date"`
	Title string    `json:"title"`
}
