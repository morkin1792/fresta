package whatsmeow

import (
	"testing"

	"github.com/polymorfa/hypermeow/types"
	waLog "github.com/polymorfa/hypermeow/util/log"
)

// A message to oneself names the same account as the recipient and as the sender.
// Each of its devices must still be written to once: it was twice from the second
// message on, when the list came from the cache.
func TestDevicesOnce(t *testing.T) {
	me := types.NewJID("900", types.HiddenUserServer)
	phone, web := me, me
	web.Device = 3
	cli := &Client{Log: waLog.Noop, userDevicesCache: map[types.JID]deviceCache{me: {devices: []types.JID{phone, web}}}}
	got, err := cli.GetUserDevices(t.Context(), []types.JID{me, me})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v; want each device once", got, err)
	}
}
