package main

import (
	"errors"
	"strings"
	"testing"
)

func TestPickPairingAddress(t *testing.T) {
	pairing := AndroidMdnsService{Name: "adb-1", Type: mdnsPairingType, Address: "192.168.1.50:40001"}
	connect := AndroidMdnsService{Name: "adb-1", Type: mdnsConnectType, Address: "192.168.1.50:5555"}
	other := AndroidMdnsService{Name: "adb-2", Type: mdnsPairingType, Address: "192.168.1.51:40002"}

	if addr, ok := pickPairingAddress([]AndroidMdnsService{connect, pairing}); !ok || addr != "192.168.1.50:40001" {
		t.Fatalf("single pairing service: addr=%q ok=%v", addr, ok)
	}
	if _, ok := pickPairingAddress([]AndroidMdnsService{pairing, other}); ok {
		t.Fatal("ambiguous pairing services must not be guessed")
	}
	if _, ok := pickPairingAddress([]AndroidMdnsService{connect}); ok {
		t.Fatal("no pairing service means no auto-fill")
	}
}

func TestPickConnectEndpoint(t *testing.T) {
	connectA := AndroidMdnsService{Name: "adb-A", Type: mdnsConnectType, Address: "192.168.1.50:5555"}
	connectB := AndroidMdnsService{Name: "adb-B", Type: mdnsConnectType, Address: "192.168.1.51:5556"}
	pairing := AndroidMdnsService{Name: "adb-A", Type: mdnsPairingType, Address: "192.168.1.50:40001"}

	// The pairing guid names the connect service exactly and always wins.
	if addr, ok := pickConnectEndpoint([]AndroidMdnsService{pairing, connectB, connectA}, "adb-A", "192.168.1.50:40001"); !ok || addr != "192.168.1.50:5555" {
		t.Fatalf("guid match: addr=%q ok=%v", addr, ok)
	}
	// Without a guid, the only connect endpoint on the paired host wins.
	if addr, ok := pickConnectEndpoint([]AndroidMdnsService{pairing, connectB, connectA}, "", "192.168.1.50:40001"); !ok || addr != "192.168.1.50:5555" {
		t.Fatalf("same-host fallback: addr=%q ok=%v", addr, ok)
	}
	// An endpoint on another host belongs to another phone: never guessed,
	// even when it is the only one listed.
	if _, ok := pickConnectEndpoint([]AndroidMdnsService{connectB}, "", "192.168.1.50:40001"); ok {
		t.Fatal("cross-host single endpoint must not be guessed")
	}
	// Two candidates on the paired host are ambiguous too.
	sibling := AndroidMdnsService{Name: "adb-C", Type: mdnsConnectType, Address: "192.168.1.50:5557"}
	if _, ok := pickConnectEndpoint([]AndroidMdnsService{connectA, sibling}, "", "192.168.1.50:40001"); ok {
		t.Fatal("ambiguous endpoints must not be guessed")
	}
	if _, ok := pickConnectEndpoint([]AndroidMdnsService{pairing}, "adb-A", "192.168.1.50:40001"); ok {
		t.Fatal("a pairing service is not a connect endpoint")
	}
}

func TestAndroidAddressManaged(t *testing.T) {
	if !androidAddressManaged("", "") {
		t.Fatal("an empty field is app-managed")
	}
	if !androidAddressManaged("192.168.1.50:37123", "192.168.1.50:37123") {
		t.Fatal("an untouched app-filled value is app-managed")
	}
	if androidAddressManaged("192.168.1.50:5555", "192.168.1.50:37123") {
		t.Fatal("a user-edited value must not be overwritten")
	}
	if androidAddressManaged("192.168.1.50:5555", "") {
		t.Fatal("a user-typed value with no app write must not be overwritten")
	}
}

func TestAndroidConnHint(t *testing.T) {
	services := []AndroidMdnsService{
		{Name: "adb-A", Type: mdnsPairingType, Address: "192.168.1.50:40001"},
		{Name: "adb-A", Type: mdnsConnectType, Address: "192.168.1.50:5555"},
	}
	refused := errors.New(`adb connect 192.168.1.50:40001: cannot connect to 192.168.1.50:40001: 無法連線，因為目標電腦拒絕連線。 (10061)`)

	// Using the pairing window's address for the wireless connect action.
	if hint := androidConnHint("wireless", refused, "192.168.1.50:40001", services); !strings.Contains(hint, "配對") {
		t.Fatalf("pairing address on wireless: %q", hint)
	}
	// Using the connect endpoint for pairing.
	if hint := androidConnHint("pair", refused, "192.168.1.50:5555", services); !strings.Contains(hint, "使用配對碼配對裝置") {
		t.Fatalf("connect address on pair: %q", hint)
	}
	// A refused address matching no discovered service still explains ports.
	if hint := androidConnHint("wireless", refused, "192.168.1.50:9999", services); !strings.Contains(hint, "埠") {
		t.Fatalf("generic refused wireless: %q", hint)
	}
	if hint := androidConnHint("pair", refused, "192.168.1.50:9999", services); !strings.Contains(hint, "配對埠") {
		t.Fatalf("generic refused pair: %q", hint)
	}
	// A wrong code explains itself; no address hint is appended.
	wrongCode := errors.New("adb pair 192.168.1.50:40001: Failed: Wrong pairing code")
	if hint := androidConnHint("pair", wrongCode, "192.168.1.50:40001", services); hint != "" {
		t.Fatalf("wrong code needs no address hint, got %q", hint)
	}
	// Unrelated errors get no hint either.
	if hint := androidConnHint("wireless", errors.New("接收器已重新啟動"), "192.168.1.50:5555", services); hint != "" {
		t.Fatalf("unrelated error needs no hint, got %q", hint)
	}
}
