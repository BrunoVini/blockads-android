//go:build android

package tunnel

/*
#cgo LDFLAGS: -llog
#include <android/log.h>
#include <stdlib.h>
*/
import "C"

import (
	"bufio"
	"fmt"
	"os"
	"time"
	"unsafe"
)

// The sagernet gomobile fork used to build the AAR drops x/mobile's
// stderr-to-logcat redirect, so every logf line went nowhere on device. This
// restores it: os.Stderr becomes a pipe whose lines are written to logcat
// under the tag "GoLog" (read with `adb logcat -s GoLog`).

// logcatMaxLinesPerSec caps what reaches logcat so a burst of per-flow
// failures cannot flood it; the overflow is reported as one summary line.
const logcatMaxLinesPerSec = 50

var logcatTag = C.CString("GoLog")

func init() {
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	os.Stderr = w
	go pumpToLogcat(r)
}

func pumpToLogcat(r *os.File) {
	const logSize = 1024 // matches android/log.h
	br := bufio.NewReaderSize(r, logSize)
	window := time.Now()
	lines, dropped := 0, 0
	for {
		line, _, err := br.ReadLine()
		if err != nil {
			writeLogcat("logcat pipe closed: " + err.Error())
			return
		}
		if now := time.Now(); now.Sub(window) >= time.Second {
			if dropped > 0 {
				writeLogcat(fmt.Sprintf("[BlockAds/Go] %d log lines suppressed (rate limit)", dropped))
			}
			window, lines, dropped = now, 0, 0
		}
		if lines >= logcatMaxLinesPerSec {
			dropped++
			continue
		}
		lines++
		writeLogcat(string(line))
	}
}

func writeLogcat(s string) {
	cs := C.CString(s)
	C.__android_log_write(C.ANDROID_LOG_INFO, logcatTag, cs)
	C.free(unsafe.Pointer(cs))
}
