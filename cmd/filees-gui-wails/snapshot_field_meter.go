package main

import (
	"encoding/json"
	"reflect"
	"strings"
)

// One owned previous wire view, in RAM only while explicitly measuring.
// Only these counts escape. Never derive a label from a value or map key.
type viewFieldMeter struct {
	prev   *Snapshot
	counts viewFieldCounts
}

type viewFieldCounts struct {
	Baseline, Invalid, Identical, RevisionOnly, ClockOnly, PhaseAndClock, Other int
	Fields                                                                      map[string]int
}

func (m *viewFieldMeter) observe(b []byte) {
	var current Snapshot
	if err := json.Unmarshal(b, &current); err != nil {
		m.prev = nil
		m.counts.Invalid++
		return
	}
	before := m.prev
	m.prev = &current
	if before == nil {
		m.counts.Baseline++
		return
	}
	changed := map[string]bool{}
	diffViewFields(reflect.ValueOf(before).Elem(), reflect.ValueOf(current), "", changed)
	if m.counts.Fields == nil {
		m.counts.Fields = map[string]int{}
	}
	clock, phase, other := false, false, false
	for k := range changed {
		m.counts.Fields[k]++
		switch k {
		case "revision":
		case "last_refresh", "uptime_sec", "next_cycle_at", "repositories[].cycle.cycle_id", "repositories[].cycle.last_tick_at", "repositories[].cycle.next_tick_at":
			clock = true
		case "cycle_running", "repositories[].cycle.phase":
			phase = true
		default:
			other = true
		}
	}
	switch {
	case other:
		m.counts.Other++
	case phase:
		m.counts.PhaseAndClock++
	case clock:
		m.counts.ClockOnly++
	case changed["revision"]:
		m.counts.RevisionOnly++
	default:
		m.counts.Identical++
	}
}

func diffViewFields(a, b reflect.Value, path string, out map[string]bool) {
	if reflect.DeepEqual(a.Interface(), b.Interface()) {
		return
	}
	switch a.Kind() {
	case reflect.Pointer:
		if !a.IsNil() && !b.IsNil() {
			diffViewFields(a.Elem(), b.Elem(), path, out)
			return
		}
	case reflect.Struct:
		hasFields := false
		for i := 0; i < a.NumField(); i++ {
			f := a.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if key == "-" {
				continue
			}
			if key == "" {
				key = f.Name
			}
			hasFields = true
			if path != "" {
				key = path + "." + key
			}
			diffViewFields(a.Field(i), b.Field(i), key, out)
		}
		if hasFields {
			return
		}
	case reflect.Slice:
		if a.Len() == b.Len() && a.IsNil() == b.IsNil() {
			for i := 0; i < a.Len(); i++ {
				diffViewFields(a.Index(i), b.Index(i), path+"[]", out)
			}
			return
		}
	}
	out[path] = true
}
