//go:build windows

package system

import (
	"fmt"
	"syscall"
	"unsafe"
)

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

var (
	kernel32DLL         = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemPower  = kernel32DLL.NewProc("GetSystemPowerStatus")
)

// ReadBattery queries Windows GetSystemPowerStatus (covers laptop batteries and HID UPS units).
func ReadBattery() BatteryInfo {
	var st systemPowerStatus
	r, _, _ := procGetSystemPower.Call(uintptr(unsafe.Pointer(&st)))
	if r == 0 || st.BatteryFlag == 128 || st.BatteryFlag == 255 || st.BatteryLifePercent == 255 {
		return BatteryInfo{Present: false, Source: "AC Power"}
	}
	info := BatteryInfo{
		Present:   true,
		Percent:   int(st.BatteryLifePercent),
		Charging:  st.ACLineStatus == 1,
		OnBattery: st.ACLineStatus == 0,
		Source:    "Battery / UPS",
	}
	if st.BatteryLifeTime != 0xFFFFFFFF && st.BatteryLifeTime > 0 {
		mins := st.BatteryLifeTime / 60
		if mins >= 60 {
			info.TimeLeftText = fmt.Sprintf("%dh %dm", mins/60, mins%60)
		} else {
			info.TimeLeftText = fmt.Sprintf("%dm", mins)
		}
	}
	return info
}
