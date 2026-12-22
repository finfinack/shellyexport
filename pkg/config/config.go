package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	DateFmt = time.DateOnly
)

var (
	SupportedDeviceTypes = map[string]*DeviceType{
		"em-3p": {
			PathSuffix: "em-3p",
			Phases:     3,
		},
		"em-1": {
			PathSuffix: "",
			Phases:     1,
		},
	}
)

type DeviceType struct {
	PathSuffix string
	Phases     int
}

type ConfigDate time.Time

func (d *ConfigDate) UnmarshalJSON(b []byte) error {
	ts := strings.Trim(string(b), `"`)
	t, err := time.Parse(DateFmt, ts)
	if err != nil {
		return err
	}
	*d = ConfigDate(t)
	return nil
}

func (d ConfigDate) IsZero() bool {
	return time.Time(d).IsZero()
}

func (d ConfigDate) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Time(d))
}

func (d ConfigDate) Format(ts string) string {
	return time.Time(d).Format(DateFmt)
}

func (d ConfigDate) Before(e ConfigDate) bool {
	return time.Time(d).Before(time.Time(e))
}

type Config struct {
	Timeframe     *Timeframe     `json:"timeframe"`
	UserAgent     string         `json:"user_agent"`
	Server        string         `json:"server"`
	AuthKey       string         `json:"auth_key"`
	HomeAssistant *HomeAssistant `json:"home_assistant"`
	Devices       []*Device      `json:"devices"`
	GoogleSheet   *GoogleSheet   `json:"google_sheet"`
}

// HomeAssistant configures how to connect to Home Assistant.
type HomeAssistant struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type Timeframe struct {
	From         ConfigDate `json:"from"`
	To           ConfigDate `json:"to"`
	LookbackDays int        `json:"lookback_days"`
}

type Device struct {
	ID            string                 `json:"id"`
	Name          string                 `json:"name,omitempty"`
	Type          string                 `json:"type"`
	IsDisabled    bool                   `json:"disabled"`
	HomeAssistant *HomeAssistantEntities `json:"home_assistant"`
	GoogleSheet   *GoogleSheet           `json:"google_sheet"`
}

// HomeAssistantEntities lists the energy entities of a device, one per phase. If set,
// the device is read from Home Assistant instead of the Shelly cloud.
type HomeAssistantEntities struct {
	Consumption []string `json:"consumption"`
	Returned    []string `json:"returned"`
}

type GoogleSheet struct {
	SvcAcctKey    string `json:"service_account_key"`
	SheetID       string `json:"sheet_id"`
	SpreadsheetID string `json:"spreadsheet_id"`
}

func validateHomeAssistant(cfg *HomeAssistant) error {
	if cfg == nil {
		return errors.New("home_assistant must be set when a device is read from Home Assistant")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return fmt.Errorf("invalid Home Assistant url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("Home Assistant url needs to be an http or https URL")
	}
	if cfg.Token == "" {
		return errors.New("Home Assistant token needs to be set")
	}
	return nil
}

func validateEntities(entities *HomeAssistantEntities, phases int) error {
	if len(entities.Consumption) != phases {
		return fmt.Errorf("expected %d consumption entities but got %d", phases, len(entities.Consumption))
	}
	if len(entities.Returned) != 0 && len(entities.Returned) != phases {
		return fmt.Errorf("expected none or %d returned entities but got %d", phases, len(entities.Returned))
	}
	seen := map[string]bool{}
	for _, list := range [][]string{entities.Consumption, entities.Returned} {
		for _, entity := range list {
			if entity == "" {
				return errors.New("entities cannot be empty")
			}
			if seen[entity] {
				return fmt.Errorf("entity %q is used more than once", entity)
			}
			seen[entity] = true
		}
	}
	return nil
}

func Validate(config *Config) error {
	// Timeframe
	if config.Timeframe == nil {
		return errors.New("timeframe must be set")
	}
	if config.Timeframe.LookbackDays == 0 && (config.Timeframe.From.IsZero() || config.Timeframe.To.IsZero()) {
		return errors.New("either lookback_days or from and to need to be set")
	}
	if config.Timeframe.LookbackDays > 0 && (!config.Timeframe.From.IsZero() || !config.Timeframe.To.IsZero()) {
		return errors.New("when lookbac_days is set, both from and to cannot be set")
	}
	if !config.Timeframe.From.IsZero() && config.Timeframe.To.IsZero() {
		return errors.New("when lookback_days is not set, both from and to need to be set")
	}
	if config.Timeframe.To.Before(config.Timeframe.From) {
		return errors.New("from date needs to be before to date")
	}

	// Google Sheet
	if config.GoogleSheet != nil {
		if config.GoogleSheet.SvcAcctKey == "" {
			return errors.New("svc_acct_key must be set for Google Sheet exports")
		}
	}

	// Device
	if len(config.Devices) == 0 {
		return errors.New("at least one device needs to be set")
	}
	usesCloud, usesHomeAssistant := false, false
	for i, dev := range config.Devices {
		if dev.ID == "" {
			return fmt.Errorf("device ID needs to be set for device %d", i)
		}
		devType, ok := SupportedDeviceTypes[strings.ToLower(dev.Type)]
		if !ok {
			return fmt.Errorf("device type %q is not supported", dev.Type)
		}
		if dev.HomeAssistant != nil {
			if err := validateEntities(dev.HomeAssistant, devType.Phases); err != nil {
				return fmt.Errorf("invalid home_assistant config for device %d: %w", i, err)
			}
		}
		if !dev.IsDisabled {
			usesCloud = usesCloud || dev.HomeAssistant == nil
			usesHomeAssistant = usesHomeAssistant || dev.HomeAssistant != nil
		}
		if dev.GoogleSheet != nil {
			if dev.GoogleSheet.SheetID == "" && config.GoogleSheet != nil {
				dev.GoogleSheet.SheetID = config.GoogleSheet.SheetID
			}
			if dev.GoogleSheet.SheetID == "" {
				return fmt.Errorf("sheet_id must be set for device %d (or globally)", i)
			}
			if dev.GoogleSheet.SpreadsheetID == "" && config.GoogleSheet != nil {
				dev.GoogleSheet.SpreadsheetID = config.GoogleSheet.SpreadsheetID
			}
			if dev.GoogleSheet.SpreadsheetID == "" {
				return fmt.Errorf("spreadsheet_id must be set for device %d (or globally)", i)
			}
			if dev.GoogleSheet.SvcAcctKey == "" && config.GoogleSheet != nil {
				dev.GoogleSheet.SvcAcctKey = config.GoogleSheet.SvcAcctKey
			}
			if dev.GoogleSheet.SvcAcctKey == "" {
				return fmt.Errorf("service_account_key must be set for device %d (or globally)", i)
			}
		}
	}

	// Auth
	if usesCloud {
		if config.Server == "" {
			return errors.New("server needs to be set")
		}
		if config.AuthKey == "" {
			return errors.New("auth key needs to be set")
		}
	}
	if usesHomeAssistant {
		if err := validateHomeAssistant(config.HomeAssistant); err != nil {
			return err
		}
	}

	return nil
}

func ReadFromFile(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("unable to read config from %q: %s", file, err)
	}

	config := &Config{}
	if err := json.Unmarshal(data, config); err != nil {
		return nil, fmt.Errorf("unable to parse JSON in %q: %s", file, err)
	}

	if err := Validate(config); err != nil {
		return nil, err
	}

	if config.Timeframe.LookbackDays > 0 {
		config.Timeframe.From = ConfigDate(time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -config.Timeframe.LookbackDays))
		config.Timeframe.To = ConfigDate(time.Now().UTC().Truncate(24 * time.Hour))
	}

	return config, nil
}
