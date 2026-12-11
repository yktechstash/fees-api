package billing

import "time"

// Period is the Billing Period a Bill covers. Start is inclusive and End is
// exclusive; both are in UTC.
type Period struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// NewPeriod returns the Billing Period that opens at start. End is the first
// instant of the calendar month after start, as counted in loc, and is returned
// in UTC. Start is start in UTC. loc must be non-nil.
func NewPeriod(start time.Time, loc *time.Location) Period {
	local := start.In(loc)
	end := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, loc)
	return Period{Start: start.UTC(), End: end.UTC()}
}
