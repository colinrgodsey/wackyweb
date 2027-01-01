package httpapi

import (
	"reflect"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// The waiting/started signal fields (report_waiting, waiting, started,
// position) exist only in wackypub with PR #212. Access them through
// reflection so this build compiles and works against both the old and
// the new wackypub: against the old one the signal is simply absent
// (no waiting/started frames, no error) and the queue still functions.
func setReportWaiting(req *agentv1.AddAndGenerateTurnStreamRequest) {
	if req == nil {
		return
	}
	f := reflect.ValueOf(req).Elem().FieldByName("ReportWaiting")
	if f.IsValid() && f.CanSet() && f.Kind() == reflect.Bool {
		f.SetBool(true)
	}
}

// chunkSignal reports the waiting/started signal carried by a chunk, if
// the wackypub version supports it.
func chunkSignal(resp *agentv1.AddAndGenerateTurnStreamResponse) (waiting, started bool, position int) {
	v := reflect.ValueOf(resp).Elem()
	if f := v.FieldByName("Waiting"); f.IsValid() && f.Kind() == reflect.Bool {
		waiting = f.Bool()
	}
	if f := v.FieldByName("Started"); f.IsValid() && f.Kind() == reflect.Bool {
		started = f.Bool()
	}
	if f := v.FieldByName("Position"); f.IsValid() && f.Kind() == reflect.Int32 {
		position = int(f.Int())
	}
	return waiting, started, position
}
