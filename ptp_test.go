package main

import (
	"strings"
	"testing"
	"time"
)

// What pmc of linuxptp 4.2 prints.
const pmcText = `sending: GET PORT_DATA_SET
sending: GET TIME_STATUS_NP
	0050c2.fffe.123456-1 seq 0 RESPONSE MANAGEMENT PORT_DATA_SET
		portIdentity            0050c2.fffe.123456-1
		portState               SLAVE
		logMinDelayReqInterval  2
	0050c2.fffe.123456-0 seq 1 RESPONSE MANAGEMENT TIME_STATUS_NP
		master_offset              -53
		ingress_time               1766999999999999999
		gmPresent                  true
		gmIdentity                 ec4670.fffe.10ffb0
	0050c2.fffe.123456-0 seq 2 RESPONSE MANAGEMENT TIME_PROPERTIES_DATA_SET
		currentUtcOffset      37
		timeTraceable         1
`

func TestPMC(t *testing.T) {
	s, found := parsePMC(pmcText)
	if !found || s.GM != "EC-46-70-FF-FE-10-FF-B0" || !s.Traceable {
		t.Errorf("%+v", s)
	}
	if s.Domain = 127; s.refClock() != "ptp=IEEE1588-2008:EC-46-70-FF-FE-10-FF-B0:127" || !refClkPattern.MatchString(s.refClock()) || len(s.refClock()) > 64 {
		t.Error(s.refClock())
	}
	for _, c := range []struct {
		old, bad string
		found    bool
	}{{"SLAVE", "LISTENING", false}, {"SLAVE", "UNCALIBRATED", true}, {"true", "false", true}, {"-53", "250000", true}, {"ec4670.fffe.10ffb0", "x", true}} {
		if s, found := parsePMC(strings.Replace(pmcText, c.old, c.bad, 1)); s.GM != "" || found != c.found {
			t.Errorf("%s: %+v %v", c.bad, s, found)
		}
	}
	if s, found := parsePMC(""); s != (ptpState{}) || found {
		t.Error(s, found)
	}
	if c := nmosClock(s); c["ref_type"] != "ptp" || c["gmid"] != "ec-46-70-ff-fe-10-ff-b0" {
		t.Error(c)
	}
	for domain, want := range map[string]int{"": 127, "0": 0, "44": 44} {
		if got := (TR10Config{PTPDomain: domain}).ptpDomain(); got != want {
			t.Error(domain, got)
		}
	}
	if (&TR10Config{PTPDomain: "300"}).check() == nil {
		t.Error("domain 300 was accepted")
	}
}

func TestPTPFollower(t *testing.T) {
	var f ptpFollower
	a, b := ptpState{Device: "/dev/ptp0", GM: "A", Traceable: true}, ptpState{Device: "/dev/ptp0", GM: "B"}
	step := func(what string, now ptpState, same int, ended, fresh, changes bool, after time.Duration, state, heard ptpState) {
		t.Helper()
		if c, w := f.hear(now, "", same, 6, ended, fresh); c != changes || w != after || f.state != state || f.heard != heard {
			t.Errorf("%s: changed %v, again after %v, state %+v, heard %+v", what, c, w, f.state, f.heard)
		}
	}
	none, s := ptpState{}, 5*time.Second
	step("nothing there", none, 1, false, true, false, s, none, none)
	step("the first clock counts at once", a, 1, false, false, true, s, a, a)
	step("one bad answer is no fault", none, 1, false, false, false, time.Second, a, a)
	step("two are one", none, 2, false, false, false, s, a, none)
	step("the streams wait longer", none, 5, false, false, false, s, a, none)
	step("gone", none, 6, false, false, true, s, none, none)
	f.state, f.heard, f.missed = a, a, 0
	step("the first cable of two pulled", none, 0, false, false, false, time.Second, a, a)
	step("the monitors say so", none, 0, false, false, false, s, a, none)
	f.state = none
	step("back: must last", a, 1, false, false, false, s, none, a)
	step("back", a, 2, false, false, true, s, a, a)
	step("another clock must last", b, 1, false, false, false, s, a, b)
	step("another clock", b, 2, false, false, true, s, b, b)
	step("another domain without a clock", none, 1, false, true, false, s, b, none)
	step("switched off", none, 1, true, false, true, s, none, none)
}
