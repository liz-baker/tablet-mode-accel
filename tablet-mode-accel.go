package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/godbus/dbus"
	"github.com/gosuri/uilive"
	"github.com/holoplot/go-evdev"
)

const interval = 1 * time.Second

// Built-in optical pointer, which libinput treats as an ordinary mouse and so
// leaves enabled in tablet mode.
const pointerName = "SINO WEALTH USB OFN PADD"

type accelerometer struct {
	x float64
	y float64
	z float64
}

const (
	unknown int = iota
	laptop
	tablet
)

func main() {
	debug := flag.Bool("debug", false, "show accelerometer values and calculations")
	flag.Parse()

	if *debug {
		runDebug()
	} else {
		runSwitch()
	}
}

func runDebug() {
	writer := uilive.New()
	writer.Start()

	for {
		time.Sleep(interval)

		disp, err := readDisplayAccel()
		if err != nil {
			continue
		}
		base, err := readBaseAccel()
		if err != nil {
			continue
		}

		haa := hingeAxleAngle(disp)
		if haa < 10 || haa > 170 {
			fmt.Fprintf(writer, "Hinge axle angle: %.1f°", haa)
		} else {
			da := math.Atan2(disp.z, disp.x) * 180 / math.Pi
			ba := math.Atan2(base.z, base.x) * 180 / math.Pi
			lc := lidClosed()
			ha := hingeAngle(disp, base, lc)

			var tm string
			switch tabletMode(ha) {
			case unknown:
				tm = "unknown"
			case laptop:
				tm = "laptop"
			case tablet:
				tm = "tablet"
			}

			fmt.Fprintf(writer, `Hinge axle angle: %.1f°
Display angle: %.1f°
Base angle: %.1f°
Hinge angle: %.1f°
Lid closed: %t

Tablet mode: %s
`, haa, da, ba, ha, lc, tm)
		}
	}
}

func runSwitch() {
	dev, err := evdev.CreateDevice(
		"Software Tablet Mode",
		evdev.InputID{
			BusType: 0x03,
			Vendor:  0x4711,
			Product: 0x0816,
			Version: 1,
		},
		map[evdev.EvType][]evdev.EvCode{
			evdev.EV_SW: {
				evdev.SW_TABLET_MODE,
			},
		},
	)
	if err != nil {
		fmt.Printf("failed to create device: %s\n", err.Error())
		os.Exit(1)
	}

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)

	lastMode := unknown
	// Last sensor error logged, so a persistent failure is reported only once.
	lastError := ""
	logError := func(err error) {
		if err.Error() != lastError {
			lastError = err.Error()
			fmt.Printf("failed to read accelerometer: %s\n", lastError)
		}
	}
	// Non-nil while we hold an exclusive grab on the optical pointer.
	var pointer *evdev.InputDevice
exit:
	for {
		select {
		case <-c:
			break exit
		case <-time.After(interval):
			disp, err := readDisplayAccel()
			if err != nil {
				logError(err)
				break
			}

			base, err := readBaseAccel()
			if err != nil {
				logError(err)
				break
			}

			hingeAxleAngle := hingeAxleAngle(disp)
			// We cannot calc hinge angle reliable if hinge axle is almost vertical
			if hingeAxleAngle < 10 || hingeAxleAngle > 170 {
				break
			}
			hingeAngle := hingeAngle(disp, base, lidClosed())

			mode := tabletMode(hingeAngle)
			if mode != unknown && lastMode != mode {
				if mode == tablet {
					fmt.Println("SW_TABLET_MODE 1")
					writeSwTabletMode(dev, true)
				} else {
					fmt.Println("SW_TABLET_MODE 0")
					writeSwTabletMode(dev, false)
				}
				lastMode = mode
			}

			// Retried every tick in case an earlier attempt failed.
			if lastMode == tablet && pointer == nil {
				pointer = grabPointer()
			} else if lastMode == laptop && pointer != nil {
				// Closing the device releases the grab.
				pointer.Close()
				pointer = nil
			}
		}
	}

	dev.Close()
	fmt.Println("Cleaned up.")
	os.Exit(0)
}

func readDisplayAccel() (r accelerometer, err error) {
	return readAccelByLabel("accel-display")
}

func readBaseAccel() (r accelerometer, err error) {
	r, err = readAccelByLabel("accel-base")
	// The base sensor's mount matrix swaps X and Y.
	r.x, r.y = r.y, r.x
	return
}

// readAccelByLabel finds a sensor by its IIO label, since device numbers
// depend on the order in which the drivers load.
func readAccelByLabel(label string) (r accelerometer, err error) {
	paths, err := filepath.Glob("/sys/bus/iio/devices/iio:device*")
	if err != nil {
		return
	}

	for _, path := range paths {
		b, err := os.ReadFile(path + "/label")
		if err == nil && strings.TrimSpace(string(b)) == label {
			return readAccel(path)
		}
	}

	err = fmt.Errorf("no IIO device labelled %q", label)
	return
}

func readAccel(iioPath string) (r accelerometer, err error) {
	x, err := readValue(iioPath + "/in_accel_x_raw")
	if err != nil {
		return
	}

	y, err := readValue(iioPath + "/in_accel_y_raw")
	if err != nil {
		return
	}

	z, err := readValue(iioPath + "/in_accel_z_raw")
	if err != nil {
		return
	}

	return accelerometer{x, y, z}, nil
}

func readValue(path string) (v float64, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}

	i, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return
	}

	v = float64(i)
	return
}

func hingeAxleAngle(disp accelerometer) float64 {
	return math.Atan2(math.Sqrt(disp.z*disp.z+disp.x*disp.x), disp.y) * 180 / math.Pi
}

func hingeAngle(disp, base accelerometer, lidClosed bool) float64 {
	// The display panel is natively portrait, so on this unit the hinge angle
	// is base minus display: 180 deg when opened flat.
	angle := (math.Atan2(base.z, base.x) - math.Atan2(disp.z, disp.x)) * 180 / math.Pi
	angle = math.Mod(angle+720, 360)
	if lidClosed {
		angle = 0
	}
	return angle
}

func lidClosed() bool {
	conn, err := dbus.SystemBus()
	if err != nil {
		return false
	}

	v, err := conn.Object("org.freedesktop.login1", "/org/freedesktop/login1").
		GetProperty("org.freedesktop.login1.Manager.LidClosed")
	if err != nil {
		return false
	}

	closed, ok := v.Value().(bool)
	return ok && closed
}

// tabletMode returns unknown for angles where the current mode should be kept:
// around the 190 deg threshold, and around 0/360 deg, where a fully folded
// screen can read as slightly more than 0.
func tabletMode(hingeAngle float64) int {
	switch {
	case hingeAngle == 0: // lid closed
		return laptop
	case hingeAngle >= 30 && hingeAngle <= 180:
		return laptop
	case hingeAngle >= 200 && hingeAngle <= 330:
		return tablet
	default:
		return unknown
	}
}

func grabPointer() *evdev.InputDevice {
	dev, err := evdev.OpenByName(pointerName)
	if err != nil {
		fmt.Printf("failed to open pointer: %s\n", err.Error())
		return nil
	}
	if err := dev.Grab(); err != nil {
		fmt.Printf("failed to grab pointer: %s\n", err.Error())
		dev.Close()
		return nil
	}
	return dev
}

func writeSwTabletMode(dev *evdev.InputDevice, on bool) error {
	evTime := syscall.NsecToTimeval(int64(time.Now().Nanosecond()))
	var evValue int32
	if on {
		evValue = 1
	} else {
		evValue = 0
	}

	err := dev.WriteOne(&evdev.InputEvent{
		Time:  evTime,
		Type:  evdev.EV_SW,
		Code:  evdev.SW_TABLET_MODE,
		Value: evValue,
	})
	if err != nil {
		return err
	}

	err = dev.WriteOne(&evdev.InputEvent{
		Time:  evTime,
		Type:  evdev.EV_SYN,
		Code:  evdev.SYN_REPORT,
		Value: 0,
	})
	return err
}
