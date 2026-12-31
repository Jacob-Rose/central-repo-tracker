package server

import (
	"testing"
	"time"
)

func TestRepoComputers(t *testing.T) {
	now := time.Now().Unix()
	r := &Repo{
		Checkouts: []*Checkout{
			{UserID: 1, DeviceID: "a", DeviceName: "laptop", DeviceLast: now},
			{UserID: 1, DeviceID: "a", DeviceName: "laptop", DeviceLast: now}, // a second copy there
			{UserID: 1, DeviceID: "b", DeviceName: "Desktop", DeviceLast: now, SharedWith: []Sharer{{DeviceID: "c", Name: "windows", Last: now}}},
			{UserID: 2, DeviceID: "d", DeviceName: "work", DeviceLast: now}, // admins see everyone's
		},
		Others: []*copyRow{{username: "sam", device: "e", PersonRow: PersonRow{Device: "mini"}, lastSeen: now}},
	}
	if got, want := r.Mine(1), (Computers{3, "Desktop\nlaptop\nwindows"}); got != want {
		t.Errorf("Mine = %+v, want %+v", got, want)
	}
	if got, want := r.Theirs(1), (Computers{2, "sam/mini\nwork"}); got != want {
		t.Errorf("Theirs = %+v, want %+v", got, want)
	}
	if got := (&Repo{}).Mine(1); got.N != 0 {
		t.Errorf("no copies: %+v", got)
	}
}
