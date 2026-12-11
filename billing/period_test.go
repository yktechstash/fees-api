package billing

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
)

func TestNewPeriod(t *testing.T) {
	tbilisi, err := time.LoadLocation("Asia/Tbilisi")
	require.NoError(t, err)
	tests := []struct {
		name    string
		start   time.Time
		loc     *time.Location
		wantEnd time.Time
	}{
		{"mid-month UTC", time.Date(2026, 5, 14, 10, 0, 0, 0, time.UTC), time.UTC,
			time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)},
		{"Tbilisi already in next month; ends the month after", time.Date(2026, 1, 31, 21, 0, 0, 0, time.UTC), tbilisi,
			time.Date(2026, 2, 28, 20, 0, 0, 0, time.UTC)},
		{"Tbilisi year rollover in local time", time.Date(2026, 12, 31, 19, 59, 59, 0, time.UTC), tbilisi,
			time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)},
		{"start exactly at local midnight on the 1st", time.Date(2026, 2, 28, 20, 0, 0, 0, time.UTC), tbilisi,
			time.Date(2026, 3, 31, 20, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewPeriod(tt.start, tt.loc)
			require.True(t, tt.start.Equal(got.Start), "start: got %s", got.Start)
			require.True(t, tt.wantEnd.Equal(got.End), "end: got %s", got.End)
			require.Equal(t, time.UTC, got.Start.Location())
			require.Equal(t, time.UTC, got.End.Location())
		})
	}
}
