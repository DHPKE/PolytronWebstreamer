package main

import (
	"strings"
	"testing"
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
	s := parsePMC(pmcText)
	if s.GM != "EC-46-70-FF-FE-10-FF-B0" || !s.Traceable {
		t.Errorf("%+v", s)
	}
	if s.Domain = 127; s.refClock() != "ptp=IEEE1588-2008:EC-46-70-FF-FE-10-FF-B0:127" || !refClkPattern.MatchString(s.refClock()) || len(s.refClock()) > 64 {
		t.Error(s.refClock())
	}
	for old, bad := range map[string]string{"SLAVE": "LISTENING", "true": "false", "-53": "250000", "ec4670.fffe.10ffb0": "x"} {
		if s := parsePMC(strings.Replace(pmcText, old, bad, 1)); s.GM != "" {
			t.Errorf("%s: %+v", bad, s)
		}
	}
	if s := parsePMC(""); s != (ptpState{}) {
		t.Error(s)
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
