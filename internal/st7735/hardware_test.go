package st7735

import (
	"io"
	"os"
	"regexp"
	"strconv"
	"testing"
)

// These values were found by testing on the panel and cannot be checked any
// other way. Change one only after retesting on hardware, then update this
// test and the "Burst tuning" section of README.md.
func TestHardwareTunedValues(t *testing.T) {
	const (
		maxChunk = 160     // larger chunks scramble the panel
		delayUS  = 450     // 300 garbles, 400 has color errors
		busHz    = 400_000 // the delay was tuned at this bus speed
	)
	if burstMaxLen != maxChunk {
		t.Errorf("burstMaxLen = %d, hardware-tested value is %d", burstMaxLen, maxChunk)
	}
	if burstDelayUS != delayUS {
		t.Errorf("burstDelayUS = %d, hardware-tested value is %d", burstDelayUS, delayUS)
	}

	script, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^I2C_HZ=(\d+)$`).FindSubmatch(script)
	if m == nil {
		t.Fatal("install.sh: no I2C_HZ= line")
	}
	if got := string(m[1]); got != strconv.Itoa(busHz) {
		t.Errorf("install.sh I2C_HZ = %s, burst timing was tuned at %d", got, busHz)
	}
}

// An I2C read hangs the bridge MCU until it is power-cycled, so the
// connection must not offer one.
func TestBridgeIsWriteOnly(t *testing.T) {
	if _, ok := any(&i2cConn{}).(io.Reader); ok {
		t.Error("i2cConn implements io.Reader; reading the bridge crashes it (see README.md)")
	}
}
