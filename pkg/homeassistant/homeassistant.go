// Package homeassistant reads daily energy statistics from Home Assistant.
package homeassistant

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/url"
	"strings"
	"time"

	"github.com/finfinack/shellyExport/pkg/config"
	"github.com/finfinack/shellyExport/pkg/shelly"
	"golang.org/x/net/websocket"
)

const (
	websocketPath = "/api/websocket"

	requestTimeout  = time.Minute
	maxResponseSize = 32 << 20 // 32 MiB
)

type statisticsRow struct {
	Start  int64    `json:"start"`  // Unix time in milliseconds.
	Change *float64 `json:"change"` // Not set if there is no data.
}

// dailyEnergy maps a day (time.DateOnly) to the energy in Wh for each entity.
type dailyEnergy map[string]map[string]float64

// PullStatistics fetches the daily statistics for all days in [from, to).
//
// Days before the first one with complete data are omitted so that they do not replace
// data exported earlier from another source. That first day is marked as missing because it
// is most likely partial, and so are later days without data.
func PullStatistics(ctx context.Context, cfg *config.HomeAssistant, dev *config.Device, from, to time.Time) (*shelly.PowerConsumptionStatistics, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	log.Printf("requesting Home Assistant stats for device %q (ID %s) from %q to %q\n", dev.Name, dev.ID, from.Format(time.DateOnly), to.Format(time.DateOnly))

	// Unlike the REST API, the WebSocket API allows non-admin users to read statistics.
	c, err := connect(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("unable to connect to Home Assistant: %w", err)
	}
	defer c.conn.Close()

	// Statistics are aggregated by day in the time zone of Home Assistant but returned in UTC.
	haCfg := struct {
		TimeZone string `json:"time_zone"`
	}{}
	if err := c.call("get_config", nil, &haCfg); err != nil {
		return nil, fmt.Errorf("unable to fetch Home Assistant config: %w", err)
	}
	if haCfg.TimeZone == "" {
		return nil, fmt.Errorf("Home Assistant did not return a time zone")
	}
	loc, err := time.LoadLocation(haCfg.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("unable to load Home Assistant time zone %q: %w", haCfg.TimeZone, err)
	}

	entities := append(append([]string{}, dev.HomeAssistant.Consumption...), dev.HomeAssistant.Returned...)
	statistics := map[string][]*statisticsRow{}
	if err := c.call("recorder/statistics_during_period", map[string]any{
		// Without an offset, times are in the time zone of Home Assistant.
		// The day before is only used to tell whether the first day is complete.
		"start_time": from.AddDate(0, 0, -1).Format(time.DateTime),
		// The day which contains the end time is included in full.
		"end_time":      to.AddDate(0, 0, -1).Format(time.DateTime),
		"statistic_ids": entities,
		"period":        "day",
		"types":         []string{"change"},
		"units":         map[string]string{"energy": "Wh"}, // Shelly devices count in Wh.
	}, &statistics); err != nil {
		return nil, fmt.Errorf("unable to fetch statistics: %w", err)
	}

	energy := dailyEnergy{}
	for _, entity := range entities {
		found := false
		for _, row := range statistics[entity] {
			if row == nil || row.Change == nil {
				continue
			}
			day := time.UnixMilli(row.Start).In(loc).Format(time.DateOnly)
			if energy[day] == nil {
				energy[day] = map[string]float64{}
			}
			energy[day][entity] = *row.Change
			found = true
		}
		if !found {
			return nil, fmt.Errorf("no energy statistics for entity %q in the selected timeframe", entity)
		}
	}

	return toStatistics(dev, energy, len(entities), from, to)
}

func toStatistics(dev *config.Device, energy dailyEnergy, numEntities int, from, to time.Time) (*shelly.PowerConsumptionStatistics, error) {
	devType := config.SupportedDeviceTypes[strings.ToLower(dev.Type)]
	phases := make([][]*shelly.Entry, devType.Phases)
	sum := []*shelly.Entry{}

	for date := from; date.Before(to); date = date.AddDate(0, 0, 1) {
		values := energy[date.Format(time.DateOnly)]
		isMissing := len(values) < numEntities
		if isMissing && len(sum) == 0 {
			continue
		}
		if len(sum) == 0 && len(energy[date.AddDate(0, 0, -1).Format(time.DateOnly)]) < numEntities {
			log.Printf("no complete Home Assistant data for device %q before %s (marking this first day as missing because it may be partial)\n", dev.Name, date.Format(time.DateOnly))
			isMissing = true
		}

		total := &shelly.Entry{DateTime: shelly.ShellyTime(date), IsMissing: isMissing}
		for i := range phases {
			entry := &shelly.Entry{
				DateTime:    shelly.ShellyTime(date),
				IsMissing:   isMissing,
				Consumption: values[dev.HomeAssistant.Consumption[i]],
			}
			if len(dev.HomeAssistant.Returned) > 0 {
				entry.Reversed = values[dev.HomeAssistant.Returned[i]]
			}
			total.Consumption += entry.Consumption
			total.Reversed += entry.Reversed
			phases[i] = append(phases[i], entry)
		}
		sum = append(sum, total)
	}
	if len(sum) == 0 {
		return nil, fmt.Errorf("no day with data for all entities of device %q", dev.Name)
	}

	stats := &shelly.PowerConsumptionStatistics{DeviceType: devType}
	switch devType.Phases {
	case 1:
		stats.Stats1p = &shelly.PowerConsumptionStatistics1p{Interval: "day", History: phases[0]}
	case 3:
		stats.Stats3p = &shelly.PowerConsumptionStatistics3p{Interval: "day", History: phases, Sum: sum}
	default:
		return nil, fmt.Errorf("unsupported amount of phases: %d", devType.Phases)
	}
	return stats, nil
}

// client is an authenticated connection to the Home Assistant WebSocket API.
// https://developers.home-assistant.io/docs/api/websocket
type client struct {
	conn   *websocket.Conn
	dec    *json.Decoder
	lastID int
}

func connect(ctx context.Context, cfg *config.HomeAssistant) (*client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid Home Assistant URL: %w", err)
	}
	origin := u.String()
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return nil, fmt.Errorf("unsupported scheme in Home Assistant URL: %q", u.Scheme)
	}
	wsCfg, err := websocket.NewConfig(u.JoinPath(websocketPath).String(), origin)
	if err != nil {
		return nil, fmt.Errorf("invalid Home Assistant URL: %w", err)
	}
	conn, err := wsCfg.DialContext(ctx)
	if err != nil {
		return nil, err
	}
	c := &client{conn: conn, dec: json.NewDecoder(io.LimitReader(conn, maxResponseSize))}
	if err := c.authenticate(ctx, cfg.Token); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *client) authenticate(ctx context.Context, token string) error {
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("unable to set deadline: %w", err)
		}
	}
	msg := struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{}
	if err := c.dec.Decode(&msg); err != nil {
		return fmt.Errorf("unable to read authentication request: %w", err)
	}
	if msg.Type != "auth_required" {
		return fmt.Errorf("unexpected message %q instead of authentication request", msg.Type)
	}
	if err := websocket.JSON.Send(c.conn, map[string]string{"type": "auth", "access_token": token}); err != nil {
		return fmt.Errorf("unable to send authentication: %w", err)
	}
	if err := c.dec.Decode(&msg); err != nil {
		return fmt.Errorf("unable to read authentication response: %w", err)
	}
	if msg.Type != "auth_ok" {
		return fmt.Errorf("authentication failed: %s: %q", msg.Type, msg.Message)
	}
	return nil
}

// call sends a command, which may have additional fields, and decodes its result into out.
func (c *client) call(command string, fields map[string]any, out any) error {
	c.lastID++
	req := map[string]any{"id": c.lastID, "type": command}
	maps.Copy(req, fields)
	if err := websocket.JSON.Send(c.conn, req); err != nil {
		return fmt.Errorf("unable to send command: %w", err)
	}

	resp := struct {
		ID      int             `json:"id"`
		Type    string          `json:"type"`
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{}
	if err := c.dec.Decode(&resp); err != nil {
		return fmt.Errorf("unable to read response: %w", err)
	}
	if resp.ID != c.lastID || resp.Type != "result" {
		return fmt.Errorf("unexpected response %q with ID %d", resp.Type, resp.ID)
	}
	if !resp.Success {
		return fmt.Errorf("command failed: %s: %q", resp.Error.Code, resp.Error.Message)
	}
	if err := json.Unmarshal(resp.Result, out); err != nil {
		return fmt.Errorf("unable to parse result: %w", err)
	}
	return nil
}
