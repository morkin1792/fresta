package core

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/proto/waAdv"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/libsignal-protocol-go/ecc"
	"github.com/polymorfa/libsignal-protocol-go/keys/identity"
	"github.com/polymorfa/libsignal-protocol-go/keys/prekey"
	"github.com/polymorfa/libsignal-protocol-go/util/optional"
)

// TestSignalSessionRace checks the patch in hypermeow (signalLock): a device
// that encrypts from several goroutines while it decrypts must never use a key
// twice. Without the patch the other end cannot read some of the messages,
// which is how a call offer sent right after a control message got lost.
func TestSignalSessionRace(t *testing.T) {
	ctx := context.Background()
	open := func(jid types.JID) *whatsmeow.Client {
		db, err := sqlstore.New(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "s.db")+
			"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		dev := db.NewDevice()
		dev.ID, dev.LID = &jid, jid
		dev.Account = &waAdv.ADVSignedDeviceIdentity{
			Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64),
		}
		if err := dev.Save(ctx); err != nil {
			t.Fatal(err)
		}
		return whatsmeow.NewClient(dev, nil)
	}
	ja := types.JID{User: "100", Device: 1, Server: types.HiddenUserServer}
	jb := types.JID{User: "100", Device: 2, Server: types.HiddenUserServer}
	a, b := open(ja), open(jb)

	one, err := b.Store.PreKeys.GenOnePreKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	signed := b.Store.SignedPreKey
	bundle := prekey.NewBundle(b.Store.RegistrationID, uint32(jb.Device), optional.NewOptionalUint32(one.KeyID), signed.KeyID,
		ecc.NewDjbECPublicKey(*one.Pub), ecc.NewDjbECPublicKey(*signed.Pub), *signed.Signature,
		identity.NewKey(ecc.NewDjbECPublicKey(*b.Store.IdentityKey.Pub)))

	encrypt := func(c *whatsmeow.Client, to types.JID, bundle *prekey.Bundle) *waBinary.Node {
		n, _, err := c.DangerousInternals().EncryptMessageForDevice(ctx, []byte("x"), to, bundle, nil, nil)
		if err != nil {
			t.Error(err)
			return nil
		}
		return n
	}
	decrypt := func(c *whatsmeow.Client, from types.JID, n *waBinary.Node) {
		if n == nil {
			return
		}
		_, _, err := c.DangerousInternals().DecryptDM(ctx, n, from, n.AttrGetter().String("type") == "pkmsg", time.Now())
		if err != nil {
			t.Errorf("%s cannot read a message: %v", c.Store.ID, err)
		}
	}
	decrypt(b, ja, encrypt(a, jb, bundle))
	decrypt(a, jb, encrypt(b, ja, nil))

	const n = 40
	var fromB []*waBinary.Node
	for range n {
		fromB = append(fromB, encrypt(b, ja, nil))
	}
	var mu sync.Mutex
	var fromA []*waBinary.Node
	add := func(m *waBinary.Node) { mu.Lock(); fromA = append(fromA, m); mu.Unlock() }
	var wg sync.WaitGroup
	wg.Go(func() { // as call signalling does
		for range n {
			add(encrypt(a, jb, nil))
		}
	})
	wg.Go(func() { // as sending a message does
		for range n {
			nodes, _, err := a.DangerousInternals().EncryptMessageForDevices(ctx, []types.JID{jb}, "ID", []byte("x"), nil, nil)
			if err != nil || len(nodes) != 1 {
				t.Errorf("batch: %d nodes, %v", len(nodes), err)
				continue
			}
			add(&nodes[0].Content.([]waBinary.Node)[0])
		}
	})
	wg.Go(func() {
		for _, m := range fromB {
			decrypt(a, jb, m)
		}
	})
	wg.Wait()
	for _, m := range fromA {
		decrypt(b, ja, m)
	}
}
