// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package mls

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests here hold what an adversarial review of the package found:
// each fails without the change it covers.

// trio is a group of alice, bob and carol, made by alice.
func trio(t testing.TB, cfg Config) (alice, bob, carol *client) {
	t.Helper()
	alice, bob, carol = newClient(t, testSuite, "alice"), newClient(t, testSuite, "bob"), newClient(t, testSuite, "carol")
	var err error
	alice.group, err = CreateGroup(randomID(t), alice.signer, alice.cred, CreateOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := alice.group.Commit(CommitOptions{Add: []*KeyPackage{bob.kp, carol.kp}})
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.group.Merge(sc); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*client{bob, carol} {
		c.group, err = JoinGroup(sc.Welcome(), c.kp, c.secrets, c.signer, JoinOptions{}, cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
	return alice, bob, carol
}

// proposalFrom signs a proposal as a sender outside the group: a client
// proposing its own add, or an external sender.
func proposalFrom(t testing.TB, signer *SignatureKey, sd sender, groupID []byte, epoch uint64, pr *proposal) []byte {
	t.Helper()
	s, err := suiteFor(signer.CipherSuite())
	if err != nil {
		t.Fatal(err)
	}
	a := &authenticatedContent{
		wireFormat: WireFormatPublicMessage,
		content:    framedContent{groupID: groupID, epoch: epoch, sender: sd, contentType: contentProposal, proposal: pr},
	}
	if err := s.signContent(signer, a, nil); err != nil {
		t.Fatal(err)
	}
	return encode((&mlsMessage{wireFormat: WireFormatPublicMessage, public: &publicMessage{content: a.content, auth: a.auth}}).marshal)
}

// The epoch's encryption secret is gone once it seeds the secret tree, so
// a state taken after a message was read cannot open it again.
func TestEncryptionSecretDeleted(t *testing.T) {
	alice, bob := pair(t, Config{})
	msg, err := alice.group.Encrypt([]byte("read and deleted"), nil)
	if err != nil {
		t.Fatal(err)
	}
	deliver(t, msg, bob)
	for _, g := range []*Group{alice.group, bob.group} {
		if g.es.encryption != nil {
			t.Fatal("the encryption secret outlived the secret tree's seeding")
		}
	}
	state, err := bob.group.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	stolen, err := UnmarshalGroup(state, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if stolen.es.encryption != nil {
		t.Fatal("the state carries the encryption secret")
	}
	if _, err := stolen.Process(msg); err == nil {
		t.Fatal("a state taken after the read opens the message")
	}
	// A state of the earlier version, which carried it, is refused.
	old := bytes.Clone(state)
	old[0] = 1
	if _, err := UnmarshalGroup(old, Config{}); err == nil {
		t.Fatal("a state of version 1 restored")
	}
}

// A client outside the group cannot get a pending proposal into it: a
// proposal of its own add and an external sender's add or extensions are
// refused unless the application accepts them, so no commit carries one
// with IncludePending.
func TestProposalsFromOutside(t *testing.T) {
	signer, err := GenerateSignatureKey(testSuite)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicHandshake: true}
	alice := newClient(t, testSuite, "alice")
	alice.group, err = CreateGroup(randomID(t), alice.signer, alice.cred, CreateOptions{Extensions: []Extension{
		ExternalSendersExtension([]ExternalSender{{SignatureKey: signer.PublicKey(), Credential: BasicCredential([]byte("ds"))}}),
	}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	g := alice.group
	mallory := newClient(t, testSuite, "mallory")
	kp := mallory.kp.kp
	selfAdd := proposalFrom(t, mallory.signer, sender{typ: senderNewMemberProposal}, g.GroupID(), g.Epoch(), &proposal{typ: proposalAdd, add: &kp})
	dsAdd := proposalFrom(t, signer, sender{typ: senderExternal}, g.GroupID(), g.Epoch(), &proposal{typ: proposalAdd, add: &kp})
	dsExt := proposalFrom(t, signer, sender{typ: senderExternal}, g.GroupID(), g.Epoch(),
		&proposal{typ: proposalGroupContextExtensions, extensions: nil})
	for name, msg := range map[string][]byte{"own add": selfAdd, "service's add": dsAdd, "service's extensions": dsExt} {
		if _, err := g.Process(msg); err == nil {
			t.Errorf("%s became pending", name)
		}
	}
	if len(g.PendingProposals()) != 0 {
		t.Fatal("a proposal from outside is pending")
	}
	if _, err := g.Encrypt([]byte("hi"), nil); err != nil {
		t.Fatalf("encrypt after refusals: %v", err)
	}

	// The application may accept what it decides to.
	var asked []Proposal
	g.cfg.AcceptProposal = func(st GroupState, p Proposal) error {
		if !bytes.Equal(st.GroupID(), g.GroupID()) || st.Epoch() != g.Epoch() || len(st.Members()) != 1 || len(st.Extensions()) != 1 {
			t.Errorf("the hook saw the group as %x at %d with %d members", st.GroupID(), st.Epoch(), len(st.Members()))
		}
		asked = append(asked, p)
		return nil
	}
	if _, err := g.Process(selfAdd); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0].Sender.Kind != SenderNewMember || asked[0].Kind != ProposalAdd {
		t.Fatalf("asked %+v", asked)
	}
	if _, err := g.Process(selfAdd); err == nil {
		t.Fatal("a proposal pending twice")
	}

	// An add whose key package has expired is refused on arrival, so it
	// never blocks Encrypt or a commit.
	g.DiscardProposal(asked[0].Ref)
	past := time.Now().Add(-48 * time.Hour)
	stale, _, err := NewKeyPackage(mallory.signer, mallory.cred, KeyPackageOptions{
		Lifetime: Lifetime{NotBefore: uint64(past.Unix()), NotAfter: uint64(past.Add(time.Hour).Unix())},
	})
	if err != nil {
		t.Fatal(err)
	}
	skp := stale.kp
	if _, err := g.Process(proposalFrom(t, mallory.signer, sender{typ: senderNewMemberProposal}, g.GroupID(), g.Epoch(),
		&proposal{typ: proposalAdd, add: &skp})); err == nil {
		t.Fatal("an expired add became pending")
	}
}

// A member's own public proposal, echoed back, is its own message, not a
// second pending entry.
func TestOwnProposalEcho(t *testing.T) {
	alice, bob, carol := trio(t, Config{PublicHandshake: true})
	prop, err := alice.group.ProposeRemove(carol.group.Leaf(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alice.group.Process(prop); !errors.Is(err, ErrOwnMessage) {
		t.Fatalf("echo: %v", err)
	}
	if n := len(alice.group.PendingProposals()); n != 1 {
		t.Fatalf("%d pending", n)
	}
	deliver(t, prop, bob)
}

// Changes says who proposed each change: carrying Carol's own removal
// reads apart from removing her inline.
func TestChangesProposers(t *testing.T) {
	describe := func(byRef bool) Changes {
		alice, bob, carol := trio(t, Config{PublicHandshake: true})
		opts := CommitOptions{Remove: []uint32{carol.group.Leaf()}}
		if byRef {
			prop, err := carol.group.ProposeRemove(carol.group.Leaf(), nil)
			if err != nil {
				t.Fatal(err)
			}
			deliver(t, prop, alice, bob)
			opts = CommitOptions{IncludePending: true}
		}
		sc, err := bob.group.Commit(opts)
		if err != nil {
			t.Fatal(err)
		}
		if mine := sc.Changes().Proposals; len(mine) != 1 {
			t.Fatalf("the committer's own Changes list %d proposals", len(mine))
		}
		m, err := alice.group.Process(sc.Message())
		if err != nil {
			t.Fatal(err)
		}
		return m.Commit.Changes()
	}
	leave, kicked := describe(true), describe(false)
	if len(leave.Proposals) != 1 || len(kicked.Proposals) != 1 {
		t.Fatalf("proposals %d and %d", len(leave.Proposals), len(kicked.Proposals))
	}
	lp, kp := leave.Proposals[0], kicked.Proposals[0]
	if lp.Kind != ProposalRemove || string(lp.Sender.Credential.Identity) != "carol" || lp.Ref == nil {
		t.Fatalf("carried leave %+v", lp)
	}
	if kp.Kind != ProposalRemove || string(kp.Sender.Credential.Identity) != "bob" || kp.Ref != nil {
		t.Fatalf("inline removal %+v", kp)
	}

	// An add's proposal names the leaf it took.
	alice, _ := pair(t, Config{})
	dave := newClient(t, testSuite, "dave")
	sc, err := alice.group.Commit(CommitOptions{Add: []*KeyPackage{dave.kp}})
	if err != nil {
		t.Fatal(err)
	}
	ch := sc.Changes()
	if len(ch.Proposals) != 1 || ch.Proposals[0].Member.Leaf != ch.Added[0].Leaf {
		t.Fatalf("add proposal %+v, added %+v", ch.Proposals, ch.Added)
	}
}

// A leaf keeps its credential through a path unless the application
// accepts the new one as its successor, and Changes shows what it was.
func TestCredentialSuccessor(t *testing.T) {
	rename := func(cfg Config) (*Message, error) {
		alice, bob := pair(t, cfg)
		x := leafNodeIndex(bob.group.Leaf())
		renamed := *bob.group.tree.nodes[x].leaf
		renamed.credential = BasicCredential([]byte("carol"))
		bob.group.tree.nodes[x].leaf = &renamed
		sc, err := bob.group.Commit(CommitOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return alice.group.Process(sc.Message())
	}
	if _, err := rename(Config{PublicHandshake: true}); err == nil {
		t.Fatal("a path renamed its leaf")
	}
	var seen [][2]string
	m, err := rename(Config{PublicHandshake: true, CheckSuccessor: func(old, new Credential) error {
		seen = append(seen, [2]string{string(old.Identity), string(new.Identity)})
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	ch := m.Commit.Changes()
	if len(seen) != 1 || seen[0] != [2]string{"bob", "carol"} {
		t.Fatalf("asked %v", seen)
	}
	if len(ch.Replaced) != 1 || string(ch.Replaced[0].Credential.Identity) != "bob" || string(ch.Updated[0].Credential.Identity) != "carol" {
		t.Fatalf("changes %+v", ch)
	}
}

// A group whose handshakes are public refuses a commit sent encrypted.
func TestPrivateHandshakeRefused(t *testing.T) {
	alice, bob := pair(t, Config{PublicHandshake: true})
	bob.group.cfg.PublicHandshake = false
	sc, err := bob.group.Commit(CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := PeekMessage(sc.Message()); err != nil || info.WireFormat != WireFormatPrivateMessage {
		t.Fatalf("%+v, %v", info, err)
	}
	if _, err := alice.group.Process(sc.Message()); err == nil {
		t.Fatal("an encrypted commit was staged")
	}
}

// A tree of more than MaxLeaves leaves is refused while it is decoded.
func TestTreeBound(t *testing.T) {
	huge := encode(func(w *writer) {
		w.nested(func(w *writer) {
			for range 2 * MaxLeaves {
				w.u8(0) // a blank node
			}
		})
	})
	if _, err := parseTree(huge); err == nil {
		t.Fatal("a tree past MaxLeaves parsed")
	}
}

// What the package returns shares no memory with the group's tree.
func TestReturnedCopies(t *testing.T) {
	alice, _ := pair(t, Config{})
	before := alice.group.tree.treeHash(alice.group.s)
	for _, m := range alice.group.Members() {
		m.Credential.Identity[0] ^= 1
		m.Capabilities.CipherSuites[0] = 0
	}
	if !bytes.Equal(before, alice.group.tree.treeHash(alice.group.s)) {
		t.Fatal("changing a returned member changed the tree")
	}
	kp := newClient(t, testSuite, "dave").kp
	c := kp.Credential()
	c.Identity[0] ^= 1
	if string(kp.Credential().Identity) != "dave" {
		t.Fatal("changing a returned credential changed the key package")
	}
}

// An external joiner's leaf claims the extensions it was told it
// supports, not the group's.
func TestExternalJoinerCapabilities(t *testing.T) {
	const ext ExtensionType = 0xF0F0
	cfg := Config{PublicHandshake: true}
	alice := newClient(t, testSuite, "alice")
	var err error
	alice.group, err = CreateGroup(randomID(t), alice.signer, alice.cred,
		CreateOptions{Extensions: []Extension{RequiredCapabilitiesExtension([]ExtensionType{ext}, nil, nil)},
			SupportedExtensions: []ExtensionType{ext}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	gi, err := alice.group.GroupInfo(GroupInfoOptions{RatchetTree: true, ExternalPub: true})
	if err != nil {
		t.Fatal(err)
	}
	bob := newClient(t, testSuite, "bob")
	if _, _, err := JoinExternal(gi, bob.signer, bob.cred, ExternalJoinOptions{}, cfg); err == nil {
		t.Fatal("a joiner that supports no required extension joined")
	}
	g, msg, err := JoinExternal(gi, bob.signer, bob.cred, ExternalJoinOptions{SupportedExtensions: []ExtensionType{ext}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	m, err := alice.group.Process(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(m.Commit.Changes().Added[0].Capabilities.Extensions, ext) || g == nil {
		t.Fatal("the joiner's leaf does not list the extension")
	}
}

// A key package's init key takes an application's sealed bytes, which
// only its secrets open, under the same label and context.
func TestKeyPackageSeal(t *testing.T) {
	c := newClient(t, testSuite, "carol")
	sealed, err := c.kp.Seal("conversation history", []byte("ctx"), []byte("the key"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.secrets.Open(c.kp, "conversation history", []byte("ctx"), sealed)
	if err != nil || string(got) != "the key" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := c.secrets.Open(c.kp, "other label", []byte("ctx"), sealed); err == nil {
		t.Fatal("opened under another label")
	}
	if _, err := c.secrets.Open(c.kp, "conversation history", []byte("other"), sealed); err == nil {
		t.Fatal("opened under another context")
	}
	other := newClient(t, testSuite, "dave")
	if _, err := other.secrets.Open(c.kp, "conversation history", []byte("ctx"), sealed); err == nil {
		t.Fatal("opened with another key package's secrets")
	}
	for _, label := range []string{"Welcome", "UpdatePathNode", ""} {
		if _, err := c.kp.Seal(label, nil, nil); err == nil {
			t.Errorf("sealed under %q", label)
		}
	}
}

// Merging a removal deletes every secret; nothing works after it.
func TestRemovalDeletesSecrets(t *testing.T) {
	alice, bob := pair(t, Config{})
	sc, err := alice.group.Commit(CommitOptions{Remove: []uint32{bob.group.Leaf()}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := bob.group.Process(sc.Message())
	if err != nil {
		t.Fatal(err)
	}
	if err := bob.group.Merge(m.Commit); err != nil {
		t.Fatal(err)
	}
	g := bob.group
	if g.Active() || g.st != nil || g.es.init != nil || g.es.exporter != nil || len(g.priv.keys) != 0 || g.resumption != nil {
		t.Fatal("a removed member keeps secrets")
	}
	if _, err := g.Encrypt([]byte("x"), nil); !errors.Is(err, ErrInactive) {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := g.Export("x", nil, 32); !errors.Is(err, ErrInactive) {
		t.Fatalf("export: %v", err)
	}
}

// identityKey is the Ed25519 encoding of the identity point, a key of
// small order, and universal a signature that verifies under it over
// every message: R the identity, S zero.
var identityKey = append([]byte{1}, make([]byte, 31)...)

func universal() []byte { return append(slices.Clone(identityKey), make([]byte, 32)...) }

// Under an Ed25519 key of small order a signature anyone makes verifies,
// so such a key proves nothing about who signed. A key package whose
// leaf holds the identity point's key, signed with the signature that
// verifies over everything, is refused, and no signature verifies under
// such a key.
func TestSmallOrderSignatureKey(t *testing.T) {
	s, err := suiteFor(testSuite)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.checkSignaturePublicKey(identityKey); err == nil {
		t.Error("the identity point is taken as a signature key")
	}
	if err := s.verifyWithLabel(identityKey, "LeafNodeTBS", []byte("anything"), universal()); err == nil {
		t.Error("a signature under the identity point verifies")
	}
	if err := s.verifyWithLabel(slices.Clone(identityKey), "x", nil, universal()); !errors.Is(err, errSignature) {
		t.Errorf("got %v, want errSignature", err)
	}

	c := newClient(t, testSuite, "mallory")
	kp := c.kp.kp
	kp.leaf.signatureKey = slices.Clone(identityKey)
	kp.leaf.signature = universal()
	kp.signature = universal()
	forged := encode((&mlsMessage{wireFormat: WireFormatKeyPackage, keyPackage: &kp}).marshal)
	if _, err := ParseKeyPackage(forged); err == nil {
		t.Error("a key package of the identity point's key, signed by no one, was taken")
	}
}

// alias is the leaf index that wraps onto leaf when a leaf index is
// doubled into a node index in uint32.
func alias(leaf uint32) uint32 { return leaf | 1<<31 }

// noPanic runs f and turns a panic into a test failure.
func noPanic(t *testing.T, what string, f func() error) error {
	t.Helper()
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
				t.Errorf("%s panicked: %v", what, r)
			}
		}()
		err = f()
	}()
	return err
}

// wantErrContaining fails unless err is not nil and mentions want.
func wantErrContaining(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: error %v, want one mentioning %q", what, err, want)
	}
}

// A leaf index past the tree names no member, whichever way it overshoots:
// a leaf past the last one, or an index of 2^31 or more, which would
// double onto the node of a smaller leaf.
func TestALeafIndexPastTheTreeNamesNoMember(t *testing.T) {
	alice, bob := pair(t, Config{})
	n := alice.group.tree.numLeaves()
	for _, i := range []uint32{n, n + 1, alias(0), alias(1), 1 << 31, ^uint32(0)} {
		if m, ok := alice.group.Member(i); ok {
			t.Errorf("Member(%d) found %q", i, m.Credential.Identity)
		}
		if l := alice.group.tree.leaf(i); l != nil {
			t.Errorf("tree.leaf(%d) returned a leaf", i)
		}
		if _, err := alice.group.ProposeRemove(i, nil); err == nil {
			t.Errorf("ProposeRemove(%d) accepted a leaf the tree does not have", i)
		}
	}
	for _, x := range []uint32{nodeWidth(n), nodeWidth(n) + 1, 1 << 31, ^uint32(0)} {
		if p := directPath(x, n); len(p) != 0 {
			t.Errorf("directPath of node %d, outside the tree, is %v", x, p)
		}
	}
	if _, ok := alice.group.Member(bob.group.Leaf()); !ok {
		t.Error("Member does not find a member at its real leaf")
	}
}

// A member cannot commit its own removal by naming its leaf as the alias
// of it (RFC 9420, Section 12.2), and a commit that names another member's
// alias is refused by the members it reaches and by a delivery service,
// without a panic.
func TestACommitCannotRemoveThroughALeafAlias(t *testing.T) {
	cfg := Config{PublicHandshake: true}
	alice, bob, carol := trio(t, cfg)
	gi, err := alice.group.GroupInfo(GroupInfoOptions{RatchetTree: true})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := NewPublicGroup(gi, JoinOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.group.Commit(CommitOptions{Remove: []uint32{alias(bob.group.Leaf())}}); err == nil {
		t.Error("Commit removed the committer through the alias of its leaf")
	}
	if _, err := bob.group.Commit(CommitOptions{Remove: []uint32{alias(carol.group.Leaf())}}); err == nil {
		t.Error("Commit removed a member through the alias of its leaf")
	}

	// A modified client sends the commit anyway.
	g := bob.group
	msg, err := g.protect(&authenticatedContent{wireFormat: WireFormatPublicMessage, content: framedContent{
		groupID: g.ctx.groupID, epoch: g.ctx.epoch, sender: sender{typ: senderMember, index: g.priv.leaf},
		contentType: contentCommit,
		commit: &commit{proposals: []proposalOrRef{
			{proposal: &proposal{typ: proposalRemove, remove: alias(carol.group.Leaf())}},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for name, process := range map[string]func([]byte) (*Message, error){
		"alice": alice.group.Process, "carol": carol.group.Process, "PublicGroup": ds.Process,
	} {
		var m *Message
		err := noPanic(t, name+" Process", func() error {
			var err error
			m, err = process(msg)
			return err
		})
		wantErrContaining(t, name, err, "holds no member")
		if m != nil && m.Commit != nil && m.Commit.Changes().RemovesSelf {
			t.Errorf("%s: the alias of carol's leaf removes carol", name)
		}
	}
	if _, err := carol.group.Encrypt([]byte("still a member"), nil); err != nil {
		t.Errorf("carol after the refused commit: %v", err)
	}
}

// An external sender, such as a delivery service, proposes removing a
// member under its leaf and under the alias of it. Only the first becomes
// pending, so the next commit with IncludePending goes through.
func TestAnExternalRemoveOfALeafAliasIsRefused(t *testing.T) {
	dsKey, err := GenerateSignatureKey(testSuite)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicHandshake: true}
	alice, bob, carol := newClient(t, testSuite, "alice"), newClient(t, testSuite, "bob"), newClient(t, testSuite, "carol")
	alice.group, err = CreateGroup(randomID(t), alice.signer, alice.cred, CreateOptions{Extensions: []Extension{
		ExternalSendersExtension([]ExternalSender{{SignatureKey: dsKey.PublicKey(), Credential: BasicCredential([]byte("ds"))}}),
	}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := alice.group.Commit(CommitOptions{Add: []*KeyPackage{bob.kp, carol.kp}})
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.group.Merge(sc); err != nil {
		t.Fatal(err)
	}
	g := alice.group
	for _, leaf := range []uint32{1, alias(1)} {
		msg, err := ProposeExternalRemove(dsKey, g.GroupID(), g.Epoch(), 0, leaf)
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.Process(msg)
		switch {
		case leaf == 1 && err != nil:
			t.Fatal(err)
		case leaf != 1 && err == nil:
			t.Errorf("an external remove of leaf %d became pending", leaf)
		}
	}
	var staged *StagedCommit
	err = noPanic(t, "Commit", func() error {
		var err error
		staged, err = g.Commit(CommitOptions{IncludePending: true})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := staged.Changes().Removed; len(got) != 1 || got[0].Leaf != 1 {
		t.Errorf("the commit removed %v, want leaf 1 only", got)
	}
}

// A member whose leaf is the alias of its real leaf cannot commit, and a
// public commit sent from the alias of a leaf is refused by every member
// and by a delivery service, so no leaf is ever signed over the alias.
func TestACommitFromALeafAliasIsRefused(t *testing.T) {
	cfg := Config{PublicHandshake: true}
	alice, bob := pair(t, cfg)
	gi, err := alice.group.GroupInfo(GroupInfoOptions{RatchetTree: true})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := NewPublicGroup(gi, JoinOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	own := bob.group.Leaf()

	// A modified client sends a commit as the alias of its leaf.
	g := bob.group
	msg, err := g.protect(&authenticatedContent{wireFormat: WireFormatPublicMessage, content: framedContent{
		groupID: g.ctx.groupID, epoch: g.ctx.epoch, sender: sender{typ: senderMember, index: alias(own)},
		contentType: contentCommit, commit: &commit{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for name, process := range map[string]func([]byte) (*Message, error){"alice": alice.group.Process, "PublicGroup": ds.Process} {
		_, err := process(msg)
		wantErrContaining(t, name, err, "no member at sender leaf")
	}

	// Its own Commit has no leaf to sign for.
	bob.group.priv.leaf = alias(own)
	err = noPanic(t, "Commit", func() error { _, err := bob.group.Commit(CommitOptions{}); return err })
	if err == nil {
		t.Errorf("Commit made a commit from leaf %d, which the tree does not have", alias(own))
	}
}

// Unmerged leaves in a tree that has not been checked yet may name a leaf
// past the tree; the parent hash check goes on without indexing past it
// and the unmerged leaf check refuses the tree.
func TestUnmergedLeafPastTheTreeIsRefused(t *testing.T) {
	_, _, carol := trio(t, Config{})
	tree := carol.group.tree.clone()
	var p uint32
	for x := uint32(1); x < uint32(len(tree.nodes)); x += 2 {
		if tree.nodes[x].parent != nil {
			p = x
			break
		}
	}
	if p == 0 {
		t.Fatal("the tree has no parent node")
	}
	for _, l := range []uint32{tree.numLeaves(), 1000, alias(0)} {
		tree.nodes[p].parent.unmergedLeaves = []uint32{l}
		noPanic(t, fmt.Sprintf("verifyParentHashes with unmerged leaf %d", l), func() error {
			_ = tree.verifyParentHashes(carol.group.s) // the error is the unmerged check's to report
			return nil
		})
		if err := tree.verifyUnmergedLeaves(); err == nil {
			t.Errorf("an unmerged leaf %d past the tree is accepted", l)
		}
	}
}

// smallOrderX25519 lists encodings of the X25519 points of small order,
// including the non-canonical ones: agreeing a key with any of them gives
// an all-zero output, which HPKE refuses (RFC 9180, Section 7.1.4).
func smallOrderX25519(t testing.TB) map[string][]byte {
	t.Helper()
	hexKey := func(h string) []byte {
		b, err := hex.DecodeString(h)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	top := func(first byte) []byte {
		b := bytes.Repeat([]byte{0xff}, 32)
		b[0], b[31] = first, 0x7f
		return b
	}
	one := make([]byte, 32)
	one[0] = 1
	return map[string][]byte{
		"zero":     make([]byte, 32),
		"one":      one,
		"order 8a": hexKey("e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800"),
		"order 8b": hexKey("5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157"),
		"p-1":      top(0xec),
		"p":        top(0xed),
		"p+1":      top(0xee),
	}
}

// resigned returns the client's key package with mutate applied to it and
// both its leaf and itself signed again.
func resigned(t *testing.T, c *client, mutate func(*keyPackage)) *keyPackage {
	t.Helper()
	kp := c.kp.kp
	mutate(&kp)
	s := mustSuite(t, uint16(testSuite))
	if err := kp.leaf.sign(s, c.signer, nil, 0); err != nil {
		t.Fatal(err)
	}
	var err error
	if kp.signature, err = s.signWithLabel(c.signer, "KeyPackageTBS", encode(kp.marshalContent)); err != nil {
		t.Fatal(err)
	}
	return &kp
}

// An X25519 key of small order is refused wherever the package takes an
// HPKE public key: a key package's init key, a leaf's encryption key in a
// key package or an update, and a key on a commit's path. Without it a
// client added with such a key would stop every later commit whose path
// reaches its leaf (RFC 9420, Sections 7.3 and 12.4.2).
func TestX25519KeysOfSmallOrderAreRefused(t *testing.T) {
	s := mustSuite(t, uint16(testSuite))
	_, good, err := s.generateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.checkHPKEPublicKey(good); err != nil {
		t.Fatalf("a fresh key is refused: %v", err)
	}
	for name, low := range smallOrderX25519(t) {
		t.Run(name, func(t *testing.T) {
			if err := s.checkHPKEPublicKey(low); err == nil {
				t.Error("checkHPKEPublicKey takes the key")
			}

			dave := newClient(t, testSuite, "dave")
			init := resigned(t, dave, func(kp *keyPackage) { kp.initKey = low })
			if _, err := ParseKeyPackage(encode((&mlsMessage{wireFormat: WireFormatKeyPackage, keyPackage: init}).marshal)); err == nil {
				t.Error("ParseKeyPackage takes an init key of small order")
			}
			enc := resigned(t, dave, func(kp *keyPackage) { kp.leaf.encryptionKey = low })
			if _, err := ParseKeyPackage(encode((&mlsMessage{wireFormat: WireFormatKeyPackage, keyPackage: enc}).marshal)); err == nil {
				t.Error("ParseKeyPackage takes an encryption key of small order")
			}
			alice, bob := pair(t, Config{})
			if _, err := alice.group.Commit(CommitOptions{Add: []*KeyPackage{{kp: *enc}}}); err == nil {
				t.Error("Commit adds a client whose encryption key has small order")
			}

			// An update whose leaf carries the key.
			leaf := bob.group.tree.leaf(bob.group.Leaf())
			upd := *leaf
			upd.source, upd.encryptionKey, upd.signature = leafSourceUpdate, low, nil
			if err := upd.sign(s, bob.signer, bob.group.ctx.groupID, bob.group.Leaf()); err != nil {
				t.Fatal(err)
			}
			if err := checkLeafSelf(s, &upd, bob.group.ctx.groupID, bob.group.Leaf()); err == nil {
				t.Error("an update leaf with an encryption key of small order passes its self check")
			}
		})
	}
}

// A commit whose path carries a parent key of small order, or a leaf of
// small order, is refused when it is staged.
func TestACommitPathKeyOfSmallOrderIsRefused(t *testing.T) {
	cfg := Config{PublicHandshake: true}
	for name, low := range smallOrderX25519(t) {
		t.Run(name, func(t *testing.T) {
			alice, bob, _ := trio(t, cfg)
			sc, err := bob.group.Commit(CommitOptions{})
			if err != nil {
				t.Fatal(err)
			}
			m, err := parseMessage(sc.Message())
			if err != nil {
				t.Fatal(err)
			}
			a := &authenticatedContent{wireFormat: WireFormatPublicMessage, content: m.public.content, auth: m.public.auth}
			path := a.content.commit.path
			if len(path.nodes) == 0 {
				t.Fatal("the commit has no parent keys on its path")
			}
			if _, err := alice.group.stagePublic(&alice.group.cfg, nil, a); err != nil {
				t.Fatalf("the untouched commit does not stage: %v", err)
			}
			path.nodes[0].encryptionKey = low
			_, err = alice.group.stagePublic(&alice.group.cfg, nil, a)
			wantErrContaining(t, "a parent key of small order", err, "HPKE public key")
		})
	}
}
