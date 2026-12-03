package main

import "testing"

func TestSelectControlSocket(t *testing.T) {
	for _, test := range []struct {
		name, socket, controlURL, want string
		explicit, refused              bool
	}{
		{name: "default unix", socket: "/var/run/kea/kea4-ctrl-socket", want: "/var/run/kea/kea4-ctrl-socket"},
		{name: "explicit unix", socket: "/custom/socket", explicit: true, want: "/custom/socket"},
		{name: "http replaces implicit socket", socket: "/var/run/kea/kea4-ctrl-socket", controlURL: "http://127.0.0.1:8000"},
		{name: "explicit conflict", socket: "/custom/socket", controlURL: "http://127.0.0.1:8000", explicit: true, refused: true},
		{name: "explicit empty conflict", controlURL: "http://127.0.0.1:8000", explicit: true, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := selectControlSocket(test.socket, test.controlURL, test.explicit)
			if (err != nil) != test.refused || got != test.want {
				t.Fatalf("got socket %q, error %v; want socket %q, refusal %v", got, err, test.want, test.refused)
			}
		})
	}
}
