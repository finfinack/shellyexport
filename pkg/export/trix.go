package export

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/finfinack/shellyExport/pkg/config"
	"github.com/finfinack/shellyExport/pkg/shelly"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

const (
	valueInputOptionUserEntered = "USER_ENTERED" // https://developers.google.com/sheets/api/reference/rest/v4/ValueInputOption
	insertDataOptionInsertRows  = "INSERT_ROWS"  // https://developers.google.com/sheets/api/reference/rest/v4/spreadsheets.values/append#InsertDataOption

	valueRenderOptionUnformatted  = "UNFORMATTED_VALUE" // https://developers.google.com/sheets/api/reference/rest/v4/ValueRenderOption
	dateTimeRenderOptionFormatted = "FORMATTED_STRING"  // https://developers.google.com/sheets/api/reference/rest/v4/DateTimeRenderOption

	requestTimeout = time.Minute
)

func ToGoogleSheet(ctx context.Context, stats *shelly.PowerConsumptionStatistics, cfg *config.GoogleSheet) error {
	creds, err := base64.StdEncoding.DecodeString(cfg.SvcAcctKey)
	if err != nil {
		return fmt.Errorf("unable to decode service account key: %s", err)
	}

	config, err := google.JWTConfigFromJSON(creds, sheets.SpreadsheetsScope)
	if err != nil {
		return fmt.Errorf("unable to create JWT config from JSON: %s", err)
	}

	// The timeout applies to fetching the access token as well as to the API requests.
	client := config.Client(context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: requestTimeout}))
	svc, err := sheets.NewService(ctx, option.WithHTTPClient(client))
	if err != nil {
		return fmt.Errorf("unable to create new service: %s", err)
	}

	switch stats.DeviceType.Phases {
	case 1:
		return trixExport1p(ctx, cfg, svc, stats.Stats1p)
	case 3:
		return trixExport3p(ctx, cfg, svc, stats.Stats3p)
	default:
		return fmt.Errorf("unsupported amount of phases: %d", stats.DeviceType.Phases)
	}
}

func trixExport1p(ctx context.Context, cfg *config.GoogleSheet, svc *sheets.Service, stats *shelly.PowerConsumptionStatistics1p) error {
	header := []any{
		"date",
		"total",
		"total_returned",
		"is_missing",
	}
	rows := []*trixRow{}
	for _, entry := range stats.History {
		rows = append(rows, &trixRow{
			date:      time.Time(entry.DateTime),
			isMissing: entry.IsMissing,
			values: []any{
				entry.DateTime.Format(dayFmt),
				entry.Consumption,
				entry.Reversed,
				entry.IsMissing,
			},
		})
	}
	return trixExport(ctx, cfg, svc, header, rows)
}

func trixExport3p(ctx context.Context, cfg *config.GoogleSheet, svc *sheets.Service, stats *shelly.PowerConsumptionStatistics3p) error {
	header := []any{
		"date",
		"phase_a",
		"phase_b",
		"phase_c",
		"total",
		"phase_a_returned",
		"phase_b_returned",
		"phase_c_returned",
		"total_returned",
		"is_missing",
	}
	rows := []*trixRow{}
	for i, sum := range stats.Sum {
		rows = append(rows, &trixRow{
			date:      time.Time(sum.DateTime),
			isMissing: sum.IsMissing,
			values: []any{
				sum.DateTime.Format(dayFmt),
				stats.History[0][i].Consumption,
				stats.History[1][i].Consumption,
				stats.History[2][i].Consumption,
				sum.Consumption,
				stats.History[0][i].Reversed,
				stats.History[1][i].Reversed,
				stats.History[2][i].Reversed,
				sum.Reversed,
				sum.IsMissing,
			},
		})
	}
	return trixExport(ctx, cfg, svc, header, rows)
}

// trixRow is a row for a single day. The first value is the date.
type trixRow struct {
	date      time.Time
	isMissing bool
	values    []any
}

func trixExport(ctx context.Context, cfg *config.GoogleSheet, svc *sheets.Service, header []any, rows []*trixRow) error {
	lastCol := string(rune('A' + len(header) - 1))

	// Overwrite headers
	if err := trixUpdate(ctx, cfg, svc, fmt.Sprintf("%s!A1:%s1", cfg.SheetID, lastCol), [][]any{header}); err != nil {
		return fmt.Errorf("unable to update header values: %w", err)
	}

	// Read unformatted values so that existing rows can be written back without losing precision.
	existing, err := svc.Spreadsheets.Values.Get(cfg.SpreadsheetID, fmt.Sprintf("%s!A2:%s", cfg.SheetID, lastCol)).
		ValueRenderOption(valueRenderOptionUnformatted).DateTimeRenderOption(dateTimeRenderOptionFormatted).Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("unable to read existing values: %w", err)
	}

	skip, merged, err := mergeRows(existing.Values, rows, len(header))
	if err != nil {
		return fmt.Errorf("unable to merge with existing values: %w", err)
	}
	if len(merged) == 0 {
		return nil
	}
	firstRow := 2 + skip // The first row is the header.
	if err := trixUpdate(ctx, cfg, svc, fmt.Sprintf("%s!A%d:%s%d", cfg.SheetID, firstRow, lastCol, firstRow+len(merged)-1), merged); err != nil {
		return fmt.Errorf("unable to update values: %w", err)
	}
	return nil
}

func trixUpdate(ctx context.Context, cfg *config.GoogleSheet, svc *sheets.Service, cells string, values [][]any) error {
	resp, err := svc.Spreadsheets.Values.Update(cfg.SpreadsheetID, cells, &sheets.ValueRange{Values: values}).ValueInputOption(valueInputOptionUserEntered).Context(ctx).Do()
	if err != nil {
		return err
	}
	if resp.HTTPStatusCode != 200 {
		return fmt.Errorf("HTTP code %d", resp.HTTPStatusCode)
	}
	return nil
}

// mergeRows merges rows into the existing ones by date. Rows which are marked as missing do
// not replace existing ones.
//
// It returns how many of the existing rows are before the first new one and hence do not
// change, and the values for all rows after that.
func mergeRows(existing [][]any, rows []*trixRow, numCols int) (int, [][]any, error) {
	if len(rows) == 0 {
		return 0, nil, nil
	}
	firstDate := rows[0].date

	skip, numExisting := 0, 0
	byDay := map[string][]any{}
	for _, values := range existing {
		if len(values) == 0 || values[0] == "" {
			break // end of the data
		}
		date, err := parseDate(values[0])
		if err != nil {
			return 0, nil, err
		}
		if numExisting == 0 && date.Before(firstDate) {
			skip++
			continue
		}
		numExisting++
		day := date.Format(time.DateOnly)
		if _, ok := byDay[day]; ok {
			continue // Earlier versions could leave outdated duplicates behind the current row.
		}
		byDay[day] = values
	}

	for _, row := range rows {
		day := row.date.Format(time.DateOnly)
		if _, ok := byDay[day]; ok && row.isMissing {
			log.Printf("keeping existing row for %s because the new data is missing or partial\n", day)
			continue
		}
		byDay[day] = row.values
	}

	merged := [][]any{}
	for _, day := range slices.Sorted(maps.Keys(byDay)) {
		merged = append(merged, byDay[day])
	}
	// Clear what is left over if there were duplicates.
	for len(merged) < numExisting {
		merged = append(merged, nil)
	}
	// Cells without a value would not be overwritten.
	for i := range merged {
		for len(merged[i]) < numCols {
			merged[i] = append(merged[i], "")
		}
	}
	return skip, merged, nil
}

func parseDate(value any) (time.Time, error) {
	s, ok := value.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("unable to parse row as date/time: %v", value)
	}
	date, err := time.Parse(time.DateTime, s)
	if err != nil {
		date, err = time.Parse(dayFmt, s)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("unable to parse row as date/time: %q", s)
	}
	return date, nil
}
