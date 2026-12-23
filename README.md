# shellyexport

Tool to read power consumption or production measured by Shelly devices from the Shelly cloud or Home Assistant and exporting it as either a CSV or to a Google Sheet.

## Config

```json
{
  "server": "https://shelly-145-eu.shelly.cloud",
  "auth_key": "<shelly auth key>",
  "devices": [
    {
      "id": "<shelly device ID>",
      "name": "Home",
      "type": "em-3p",
      "disabled": true,
      "google_sheet": {
        "sheet_id": "<google sheet ID>"
      }
    },
    {
      "id": "<shelly device ID>",
      "name": "Solar",
      "type": "em-1",
      "disabled": false,
      "google_sheet": {
        "sheet_id": "<google sheet ID>"
      }
    }
  ],
  "timeframe": {
    "lookback_days": 31
  },
  "google_sheet": {
    "service_account_key": "<base64 encoded service account key>",
    "spreadsheet_id": "<google spreadsheet ID>"
  }
}
```

**Shelly**

* `user_agent`: Optional field to set an HTTP User Agent different from the Go default when talking to the Shelly API.

* `auth_key` and `server`: Auth key and server required to talk to the Shelly API. Get yours by going to the [user settings](https://control.shelly.cloud/#/settings/user) and click "Get key" under "Authorization cloud key". This also reveals the `server` to talk to.

* Device `id`: The ID of the device to export. This can be seen in the [control app or Web UI](https://control.shelly.cloud/) when clicking on the device you would like to export in the settings under "Device information" (called "Device ID" as a 12 digit hex number, e.g. "aabbccddeeff").

Note: `auth_key` and `server` are only required if at least one enabled device is read from the Shelly cloud.

**Home Assistant**

Devices with a `home_assistant` section are read from the [long-term statistics](https://data.home-assistant.io/docs/statistics/) of Home Assistant (2023.3 or newer) instead of the Shelly cloud:

```json
{
  "home_assistant": {
    "url": "https://homeassistant.example.com:8123",
    "token": "<long-lived access token>"
  },
  "devices": [
    {
      "id": "<shelly device ID>",
      "name": "Home",
      "type": "em-3p",
      "home_assistant": {
        "consumption": ["sensor.home_phase_a_energy", "sensor.home_phase_b_energy", "sensor.home_phase_c_energy"],
        "returned": ["sensor.home_phase_a_energy_returned", "sensor.home_phase_b_energy_returned", "sensor.home_phase_c_energy_returned"]
      }
    }
  ]
}
```

* `token`: A long-lived access token, created in your Home Assistant profile under "Security". The token does not need to belong to an administrator, so prefer a separate user without administrator rights. Such a user can usually still control devices: keep the token secret and prefer an `https` URL.

* `consumption` and `returned`: The energy entities (not power), one for `em-1` devices or three for `em-3p` devices in the order phase A, B, C. `returned` is optional and exported as 0 if not set. Values are exported in Wh, independent of the unit shown in Home Assistant. The total of `em-3p` devices is the sum of the phases.

  For single-phase devices which measure both directions (e.g. PM Mini Gen3), the "Energy" entity counts consumed and returned energy together. Use "Energy consumed" and "Energy returned" instead, which may have to be enabled in Home Assistant first.

* Days before the first one with data in Home Assistant are not exported. That first day is marked as missing (`is_missing`) because it is most likely partial.

* To switch an existing sheet over from the Shelly cloud, the `timeframe` can stay as it is because existing rows are kept for days which Home Assistant does not have (complete) data for. To not end up with a gap, run the last export from the Shelly cloud at least one day after Home Assistant started recording the entities.

**Google Spreadsheet**

* `service_account_key`: In order to write to a Google Sheet, you need to create a service account and a [service account key](https://cloud.google.com/iam/docs/keys-create-delete#creating) in a Google Cloud project with the Google Sheets API enabled. Export the service account key as a JSON and encode it as a base64 string (`base64 -i /path/of/key.json`).

* `spreadsheet_id`: The ID of the Google Sheet that you would like to write to. This sheet needs to be shared (editor permissions) with the service account you got the key for above. The ID is part of the URL:

  E.g. for https://docs.google.com/spreadsheets/d/1p-lTV5WPMKVi8VZ_GfGrRTwsfRjHyD6vUVSzpR7RRhA/edit?gid=0#gid=0, `1p-lTV5WPMKVi8VZ_GfGrRTwsfRjHyD6vUVSzpR7RRhA1` is the ID.

* `sheet_id`: The ID of the sheet inside the Google Sheet, i.e. which tab to write to. The tab name should suffice.

Rows are matched by date: a day which is already in the sheet is updated, unless the new data is marked as missing. Days which are in the sheet but not in the new data are kept.

Note: Google Sheet configs can be made globally or locally for each device. At least the sheet ID has to be specific to a device though.

## Run on k8s

- Check Helm chart in `deploy` folder
- Ensure a configmap `shelly-config` exists, containing a key `prod` which contains a config as described above.

  ```bash
  kubectl create configmap shelly-config --from-file=prod=./config.json
  ```

- The config contains credentials. To store it as a secret instead, create it with `kubectl create secret generic shelly-config --from-file=prod=./config.json` and set these Helm values:

  ```yaml
  volumes:
    - name: config
      secret:
        secretName: shelly-config
  ```
