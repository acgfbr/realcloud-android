package main

import "testing"

func TestSmokeGrade(t *testing.T) {
	grade := func(failed ...string) *SmokeStatus {
		rep := &SmokeReport{Steps: []SmokeStep{{Name: "adb", Status: "pass"}}}
		for _, f := range failed {
			rep.Steps = append(rep.Steps, SmokeStep{Name: f, Status: "fail"})
		}
		rep.grade()
		rep.grade() // same verdict when read back from disk
		return rep.status()
	}
	if s := grade("files", "keyboard"); !s.OK || len(s.Warnings) != 2 || len(s.Failed) != 0 {
		t.Errorf("extras must only warn: %+v", s)
	}
	for _, f := range []string{"session_start", "video", "input", "text", "physical_screen", "identity", "session_end", "safety_switch"} {
		if s := grade(f, "files"); s.OK || len(s.Failed) != 1 || s.Failed[0] != f {
			t.Errorf("%s must fail the phone: %+v", f, s)
		}
	}
	if (&SmokeReport{}).OK {
		t.Error("empty report can't pass")
	}
}
