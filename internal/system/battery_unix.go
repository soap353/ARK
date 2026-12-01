//go:build !windows

package system

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

var pmsetPctRe = regexp.MustCompile(`(\d+)%`)
var pmsetTimeRe = regexp.MustCompile(`(\d+):(\d+)\s+remaining`)

// ReadBattery reads Linux /sys/class/power_supply or macOS pmset battery/UPS telemetry.
func ReadBattery() BatteryInfo {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("pmset", "-g", "batt").Output()
		if err != nil {
			return BatteryInfo{Present: false, Source: "AC Power"}
		}
		txt := string(out)
		m := pmsetPctRe.FindStringSubmatch(txt)
		if len(m) < 2 {
			return BatteryInfo{Present: false, Source: "AC Power"}
		}
		pct, _ := strconv.Atoi(m[1])
		lower := strings.ToLower(txt)
		info := BatteryInfo{
			Present:   true,
			Percent:   pct,
			Charging:  strings.Contains(lower, "charging") && !strings.Contains(lower, "discharging"),
			OnBattery: strings.Contains(lower, "discharging") || strings.Contains(lower, "battery power"),
			Source:    "Battery / UPS",
		}
		if tm := pmsetTimeRe.FindStringSubmatch(txt); len(tm) == 3 {
			h, _ := strconv.Atoi(tm[1])
			mn, _ := strconv.Atoi(tm[2])
			if h > 0 {
				info.TimeLeftText = fmt.Sprintf("%dh %dm", h, mn)
			} else if mn > 0 {
				info.TimeLeftText = fmt.Sprintf("%dm", mn)
			}
		}
		return info
	}

	entries, err := os.ReadDir("/sys/class/power_supply")
	if err != nil {
		return BatteryInfo{Present: false, Source: "AC Power"}
	}
	for _, e := range entries {
		dir := filepath.Join("/sys/class/power_supply", e.Name())
		typBytes, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil {
			continue
		}
		typ := strings.TrimSpace(string(typBytes))
		if typ != "Battery" && typ != "UPS" {
			continue
		}
		capBytes, err := os.ReadFile(filepath.Join(dir, "capacity"))
		if err != nil {
			continue
		}
		pct, err := strconv.Atoi(strings.TrimSpace(string(capBytes)))
		if err != nil {
			continue
		}
		statusBytes, _ := os.ReadFile(filepath.Join(dir, "status"))
		st := strings.ToLower(strings.TrimSpace(string(statusBytes)))
		info := BatteryInfo{
			Present:   true,
			Percent:   pct,
			Charging:  st == "charging" || st == "full",
			OnBattery: st == "discharging",
			Source:    typ,
		}
		// Optional runtime estimate from energy_now / power_now (microWh / microW)
		if enB, e1 := os.ReadFile(filepath.Join(dir, "energy_now")); e1 == nil {
			if pwB, e2 := os.ReadFile(filepath.Join(dir, "power_now")); e2 == nil {
				en, _ := strconv.ParseFloat(strings.TrimSpace(string(enB)), 64)
				pw, _ := strconv.ParseFloat(strings.TrimSpace(string(pwB)), 64)
				if en > 0 && pw > 0 && info.OnBattery {
					mins := int((en / pw) * 60.0)
					if mins >= 60 {
						info.TimeLeftText = fmt.Sprintf("%dh %dm", mins/60, mins%60)
					} else if mins > 0 {
						info.TimeLeftText = fmt.Sprintf("%dm", mins)
					}
				}
			}
		}
		return info
	}
	return BatteryInfo{Present: false, Source: "AC Power"}
}
