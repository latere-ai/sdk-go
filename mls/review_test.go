// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package mls

import (
	"bytes"
	"encoding/binary"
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

	// An add whose key package has expired may have been sent in time, so it
	// becomes pending, and a commit made now leaves it out.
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
		&proposal{typ: proposalAdd, add: &skp})); err != nil {
		t.Fatalf("an expired add: %v", err)
	}
	sc, err := g.Commit(CommitOptions{IncludePending: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(sc.Changes().Added); n != 0 {
		t.Fatalf("the commit adds %d members, want none", n)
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

// bestOf returns the shortest of runs timings of f, which discards the
// runs a busy machine slowed down.
func bestOf(runs int, f func()) time.Duration {
	best := time.Duration(1<<63 - 1)
	for range runs {
		// One run calls f until minTiming has passed and takes the mean,
		// because Go's clock on Windows can advance in steps of up to
		// 15.6ms and read 0 for a call of a few milliseconds.
		calls := 0
		start := time.Now()
		var d time.Duration
		for d < minTiming {
			f()
			calls++
			d = time.Since(start)
		}
		if per := d / time.Duration(calls); per < best {
			best = per
		}
	}
	return best
}

// minTiming is how long one timing of bestOf lasts at least: many steps of
// the coarsest clock a test machine has, so a step is a small error.
const minTiming = 50 * time.Millisecond

// wantLinear fails when an input eight times as large took twenty-four
// times as long or more. Linear work takes about eight times as long and
// quadratic work about sixty-four, so the ratio tells them apart on a
// machine of any speed, with no limit on wall-clock time.
func wantLinear(t *testing.T, what string, small, large time.Duration) {
	t.Helper()
	ratio := float64(large) / float64(small)
	t.Logf("%s: %v for n, %v for 8n, ratio %.1f", what, small, large, ratio)
	if ratio >= 24 {
		t.Errorf("%s: 8n took %.1f times as long as n, want linear growth (about 8) and under 24", what, ratio)
	}
}

// externalCommit is a commit by a client outside the group, signed with a
// key of its own, which a member or a delivery service looks at before it
// knows anything of the sender.
func externalCommit(t testing.TB, s *suite, groupID []byte, epoch uint64, ctx []byte, props []proposalOrRef, path *updatePath, signer *SignatureKey) []byte {
	t.Helper()
	a := &authenticatedContent{
		wireFormat: WireFormatPublicMessage,
		content: framedContent{
			groupID: groupID, epoch: epoch,
			sender:      sender{typ: senderNewMemberCommit},
			contentType: contentCommit,
			commit:      &commit{proposals: props, path: path},
		},
	}
	if err := s.signContent(signer, a, ctx); err != nil {
		t.Fatal(err)
	}
	a.auth.confirmationTag = make([]byte, s.nh)
	return encode((&mlsMessage{wireFormat: WireFormatPublicMessage, public: &publicMessage{content: a.content, auth: a.auth}}).marshal)
}

// externalCommitWithPSKs carries one external init and n PSK proposals
// with distinct IDs, and a path whose leaf is unsigned.
func externalCommitWithPSKs(t testing.TB, g *Group, n int) []byte {
	t.Helper()
	signer, err := GenerateSignatureKey(testSuite)
	if err != nil {
		t.Fatal(err)
	}
	props := []proposalOrRef{{proposal: &proposal{typ: proposalExternalInit, externalInit: make([]byte, 32)}}}
	for i := range n {
		id := binary.BigEndian.AppendUint32(nil, uint32(i))
		props = append(props, proposalOrRef{proposal: &proposal{typ: proposalPSK,
			psk: preSharedKeyID{typ: pskExternal, id: id, nonce: make([]byte, g.s.nh)}}})
	}
	path := &updatePath{leaf: leafNode{signatureKey: signer.PublicKey(), credential: BasicCredential([]byte("x")), source: leafSourceCommit}}
	return externalCommit(t, g.s, g.ctx.groupID, g.ctx.epoch, g.ctxBytes(), props, path, signer)
}

// The duplicate check for PSK IDs in a commit takes time in proportion to
// the number of PSKs, so a large external commit, which anyone can sign,
// costs a member and a delivery service only as much as reading it.
func TestPSKDuplicateCheckScalesLinearly(t *testing.T) {
	cfg := Config{PublicHandshake: true}
	alice, _ := pair(t, cfg)
	gi, err := alice.group.GroupInfo(GroupInfoOptions{RatchetTree: true})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := NewPublicGroup(gi, JoinOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	const n = 2000
	small, large := externalCommitWithPSKs(t, alice.group, n), externalCommitWithPSKs(t, alice.group, 8*n)
	for name, process := range map[string]func([]byte) (*Message, error){"Group": alice.group.Process, "PublicGroup": ds.Process} {
		for _, msg := range [][]byte{small, large} {
			if _, err := process(msg); err == nil {
				t.Fatalf("%s took an external commit with an unsigned leaf", name)
			}
		}
		wantLinear(t, name+".Process of an external commit with PSKs",
			bestOf(5, func() { _, _ = process(small) }), // the commit is refused; only how long that takes matters
			bestOf(3, func() { _, _ = process(large) }))
	}
}

// hostileKeyPackage is a key package, self-signed and otherwise valid,
// whose leaf carries n extensions of distinct types and lists them in its
// capabilities after junk entries that repeat one type.
func hostileKeyPackage(t *testing.T, n, junk int) []byte {
	t.Helper()
	dave := newClient(t, testSuite, "dave")
	caps := make([]ExtensionType, junk, junk+n)
	for i := range caps {
		caps[i] = 0xF000
	}
	var exts []Extension
	for i := range n {
		typ := ExtensionType(0x0100 + i)
		caps = append(caps, typ)
		exts = append(exts, Extension{Type: typ})
	}
	kp := resigned(t, dave, func(kp *keyPackage) {
		kp.leaf.capabilities.Extensions = caps
		kp.leaf.extensions = exts
	})
	return encode((&mlsMessage{wireFormat: WireFormatKeyPackage, keyPackage: kp}).marshal)
}

// The checks of a leaf's extensions against its capabilities take time in
// proportion to the lengths of the two lists, which nothing bounds, and a
// capability list that repeats an entry is still accepted, since RFC 9420
// does not forbid it.
func TestLeafExtensionChecksScaleLinearly(t *testing.T) {
	const n = 1000
	small, large := hostileKeyPackage(t, n, 10*n), hostileKeyPackage(t, 8*n, 80*n)
	for _, b := range [][]byte{small, large} {
		if _, err := ParseKeyPackage(b); err != nil {
			t.Fatalf("a key package whose capabilities repeat an entry: %v", err)
		}
	}
	wantLinear(t, "ParseKeyPackage",
		bestOf(5, func() { _, _ = ParseKeyPackage(small) }),
		bestOf(3, func() { _, _ = ParseKeyPackage(large) }))
}

// A capability list may repeat an entry, and a list longer than a short
// one is searched the same as a short one.
func TestCapabilityListsWithRepeatsAreSearched(t *testing.T) {
	for _, size := range []int{3, shortList + 1, 5 * shortList} {
		var exts []ExtensionType
		for i := range size {
			exts = append(exts, ExtensionType(0x0100+i%4)) // repeats four types
		}
		caps := Capabilities{Extensions: exts, Proposals: []uint16{0xF001, 0xF001}, Credentials: []CredentialType{CredentialBasic, CredentialBasic}}
		l := caps.lookup()
		for i := range min(size, 4) {
			if !l.supportsExtension(ExtensionType(0x0100 + i)) {
				t.Errorf("%d entries: extension 0x%04x listed and not found", size, 0x0100+i)
			}
		}
		if l.supportsExtension(0x0200) || l.supportsProposal(0xF002) || l.supportsCredential(CredentialX509) {
			t.Errorf("%d entries: a type that is not listed is found", size)
		}
		if !l.supportsExtension(ExtensionRatchetTree) || !l.supportsProposal(proposalAdd) {
			t.Errorf("%d entries: a type every client supports is not found", size)
		}
	}
}

// A commit that adds several members places each in the leftmost blank
// leaf without scanning the leaves it has just filled.
func TestAddLeafFromStartsWhereTheCallerSays(t *testing.T) {
	tree := newTree(&leafNode{})
	tree.extend() // 2 leaves
	tree.extend() // 4 leaves: [member, blank, blank, blank]
	tree.nodes[leafNodeIndex(2)] = node{leaf: &leafNode{}}
	var got []uint32
	from := uint32(0)
	for range 3 {
		i := tree.addLeafFrom(from, &leafNode{})
		got = append(got, i)
		from = i + 1
	}
	if want := []uint32{1, 3, 4}; !slices.Equal(got, want) {
		t.Errorf("leaves taken %v, want %v", got, want)
	}
	if tree.numLeaves() != 8 {
		t.Errorf("tree has %d leaves, want 8 after growing", tree.numLeaves())
	}
}

// fullUnmergedTree is a tree of n leaves, all members, in which every
// parent lists every leaf below it as unmerged, which is valid and gives
// the root a list of n.
func fullUnmergedTree(n int) *ratchetTree {
	tree := &ratchetTree{nodes: make([]node, nodeWidth(uint32(n)))}
	for i := range n {
		tree.nodes[leafNodeIndex(uint32(i))] = node{leaf: &leafNode{}}
	}
	for x := uint32(1); x < uint32(len(tree.nodes)); x += 2 {
		pn := &parentNode{}
		span := uint32(1) << level(x)
		first := (x - (span - 1)) / 2
		for l := first; l < first+span; l++ {
			pn.unmergedLeaves = append(pn.unmergedLeaves, l)
		}
		tree.nodes[x] = node{parent: pn}
	}
	return tree
}

// The check of a tree's unmerged leaves takes time in proportion to the
// size of the lists, not its square.
func TestUnmergedLeafChecksScaleLinearly(t *testing.T) {
	const n = 1 << 11
	small, large := fullUnmergedTree(n), fullUnmergedTree(8*n)
	for _, tree := range []*ratchetTree{small, large} {
		if err := tree.verifyUnmergedLeaves(); err != nil {
			t.Fatalf("a valid tree: %v", err)
		}
	}
	wantLinear(t, "verifyUnmergedLeaves",
		bestOf(5, func() { _ = small.verifyUnmergedLeaves() }),
		bestOf(3, func() { _ = large.verifyUnmergedLeaves() }))

	// The refusals the lists have still apply.
	dup := fullUnmergedTree(8)
	dup.nodes[3].parent.unmergedLeaves = []uint32{0, 1, 0}
	if err := dup.verifyUnmergedLeaves(); err == nil {
		t.Error("a list that names a leaf twice is accepted")
	}
	missing := fullUnmergedTree(8)
	missing.nodes[1].parent.unmergedLeaves = []uint32{0}
	if err := missing.verifyUnmergedLeaves(); err == nil {
		t.Error("a parent that does not list a leaf its ancestor lists is accepted")
	}
}

// An external commit's path of the wrong length is refused for its length
// before any key on it is looked at, so a path of any length costs
// nothing to refuse and none of its keys is agreed or compared.
func TestAPathOfTheWrongLengthIsRefusedBeforeItsKeys(t *testing.T) {
	cfg := Config{PublicHandshake: true}
	alice, _ := pair(t, cfg)
	g := alice.group
	signer, err := GenerateSignatureKey(testSuite)
	if err != nil {
		t.Fatal(err)
	}
	joinerLeaf := g.tree.freeLeaf()
	_, encPub, err := g.s.generateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	leaf := leafNode{encryptionKey: encPub, signatureKey: signer.PublicKey(), credential: BasicCredential([]byte("eve")),
		capabilities: defaultCapabilities(testSuite, CredentialBasic, nil, nil), source: leafSourceCommit}
	if err := leaf.sign(g.s, signer, g.ctx.groupID, joinerLeaf); err != nil {
		t.Fatal(err)
	}
	path := &updatePath{leaf: leaf}
	low := smallOrderX25519(t)["zero"]
	for range 200 {
		path.nodes = append(path.nodes, updatePathNode{encryptionKey: low})
	}
	props := []proposalOrRef{{proposal: &proposal{typ: proposalExternalInit, externalInit: make([]byte, 32)}}}
	msg := externalCommit(t, g.s, g.ctx.groupID, g.ctx.epoch, g.ctxBytes(), props, path, signer)
	_, err = g.Process(msg)
	wantErrContaining(t, "Process", err, "update path has 200 nodes")
}

// The longest vector the wire format holds is 2^30-1 bytes. The checks
// below are on lengths, so they run without a gigabyte of memory.
func TestVectorBoundsAreChecksOnLengths(t *testing.T) {
	tooLong := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, errVectorTooLong) {
			t.Errorf("%s: error %v, want one wrapping errVectorTooLong", what, err)
		}
	}
	fits := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	fits("a vector of the longest length", checkVectorLen(maxVarint))
	tooLong("a vector one byte too long", checkVectorLen(maxVarint+1))
	tooLong("a negative length", checkVectorLen(-1))

	// signWithLabel and verifyWithLabel write the label and the content
	// as vectors.
	fits("signing content of the longest length", checkSignInput("FramedContentTBS", maxVarint))
	tooLong("signing content one byte too long", checkSignInput("FramedContentTBS", maxVarint+1))

	// The ciphertext of EncryptWithLabel is the plaintext and a tag.
	fits("sealing the longest plaintext", checkEncryptInput("label", 0, maxVarint-hpkeTagSize))
	tooLong("sealing a plaintext whose ciphertext is one byte too long", checkEncryptInput("label", 0, maxVarint-hpkeTagSize+1))
	tooLong("sealing under a context too long", checkEncryptInput("label", maxVarint+1, 0))

	// A list of extensions is one vector, whatever each extension holds.
	one := func(n int) func(int) int { return func(int) int { return n } }
	fits("one extension that fills the vector", extensionsFit(1, one(maxVarint-2-4)))
	tooLong("one extension one byte too long", extensionsFit(1, one(maxVarint-2-4+1)))
	tooLong("two extensions of half a vector", extensionsFit(2, one(maxVarint/2)))
	fits("many small extensions", extensionsFit(1000, one(100)))
}

// An encoding that outgrows a vector panics with a value that
// recoverOverflow turns into an error, and any other panic goes on.
func TestOverflowPanicBecomesAnError(t *testing.T) {
	call := func(f func()) (err error) {
		defer recoverOverflow(&err)
		f()
		return nil
	}
	err := call(func() { encode(func(w *writer) { w.varint(maxVarint + 1) }) })
	if !errors.Is(err, errVectorTooLong) {
		t.Errorf("an overflowing vector: error %v", err)
	}
	if err := call(func() {}); err != nil {
		t.Errorf("no panic: %v", err)
	}
	defer func() {
		if r := recover(); r != "something else" {
			t.Errorf("another panic became %v", r)
		}
	}()
	_ = call(func() { panic("something else") })
	t.Error("another panic was swallowed")
}

// ProposeRemove refuses authenticated data over MaxContentBytes, as the
// other calls that send do.
func TestProposeRemoveBoundsAuthenticatedData(t *testing.T) {
	alice, bob := pair(t, Config{PublicHandshake: true})
	if _, err := alice.group.ProposeRemove(bob.group.Leaf(), make([]byte, MaxContentBytes+1)); err == nil {
		t.Error("ProposeRemove sent authenticated data over MaxContentBytes")
	}
	if len(alice.group.pending) != 0 {
		t.Error("the refused proposal is pending")
	}
	if _, err := alice.group.ProposeRemove(bob.group.Leaf(), make([]byte, 16)); err != nil {
		t.Errorf("ProposeRemove with authenticated data: %v", err)
	}
}

// A pending add whose key package expires before the commit does not
// block the group: Commit with IncludePending leaves it out, and the
// proposal is gone once that commit is merged (RFC 9420, Section 12.2).
func TestCommitLeavesOutAPendingAddThatExpired(t *testing.T) {
	now := time.Now()
	cfg := Config{PublicHandshake: true, Now: func() time.Time { return now }}
	alice, bob := pair(t, cfg)

	dave := newClient(t, testSuite, "dave")
	short, _, err := NewKeyPackage(dave.signer, dave.cred, KeyPackageOptions{
		Lifetime: Lifetime{NotBefore: uint64(now.Add(-time.Hour).Unix()), NotAfter: uint64(now.Add(time.Minute).Unix())},
	})
	if err != nil {
		t.Fatal(err)
	}
	kp := short.kp
	g := bob.group
	prop, err := g.protect(&authenticatedContent{wireFormat: WireFormatPublicMessage, content: framedContent{
		groupID: g.ctx.groupID, epoch: g.ctx.epoch, sender: sender{typ: senderMember, index: g.priv.leaf},
		contentType: contentProposal, proposal: &proposal{typ: proposalAdd, add: &kp},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alice.group.Process(prop); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := alice.group.Encrypt([]byte("hi"), nil); !errors.Is(err, ErrPendingProposals) {
		t.Fatalf("encrypt: %v", err)
	}

	// The key package named in the commit itself still fails it.
	if _, err := alice.group.Commit(CommitOptions{Add: []*KeyPackage{short}}); err == nil {
		t.Error("a commit adding an expired key package by name succeeded")
	}

	sc, err := alice.group.Commit(CommitOptions{IncludePending: true})
	if err != nil {
		t.Fatalf("Commit with IncludePending over an add that expired: %v", err)
	}
	if ch := sc.Changes(); len(ch.Added) != 0 || len(ch.Proposals) != 0 {
		t.Errorf("the commit covers %d proposals and adds %d members, want none", len(ch.Proposals), len(ch.Added))
	}
	deliver(t, sc.Message(), bob)
	if err := alice.group.Merge(sc); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.group.Encrypt([]byte("hi"), nil); err != nil {
		t.Errorf("Encrypt after the merge: %v", err)
	}
	if n := len(alice.group.pending); n != 0 {
		t.Errorf("%d proposals pending after the merge", n)
	}
}

// A pending update whose credential the application refuses by the time
// of the commit is left out, and a pending add that is still valid is
// covered.
func TestCommitLeavesOutAPendingUpdateThatIsNoLongerAccepted(t *testing.T) {
	refuseBob := false
	cfg := Config{PublicHandshake: true, CheckCredential: func(c Credential, _ []byte) error {
		if refuseBob && string(c.Identity) == "bob" {
			return errors.New("bob's credential is no longer valid")
		}
		return nil
	}}
	alice, bob, carol := trio(t, cfg)
	dave := newClient(t, testSuite, "dave")

	// Bob proposes an update of his leaf and Carol proposes adding Dave.
	b := bob.group
	_, encPub, err := b.s.generateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	leaf := *b.tree.leaf(b.priv.leaf)
	leaf.source, leaf.encryptionKey, leaf.parentHash = leafSourceUpdate, encPub, nil
	if err := leaf.sign(b.s, bob.signer, b.ctx.groupID, b.priv.leaf); err != nil {
		t.Fatal(err)
	}
	propose := func(g *Group, pr *proposal) {
		t.Helper()
		msg, err := g.protect(&authenticatedContent{wireFormat: WireFormatPublicMessage, content: framedContent{
			groupID: g.ctx.groupID, epoch: g.ctx.epoch, sender: sender{typ: senderMember, index: g.priv.leaf},
			contentType: contentProposal, proposal: pr,
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := alice.group.Process(msg); err != nil {
			t.Fatal(err)
		}
	}
	add := dave.kp.kp
	propose(b, &proposal{typ: proposalUpdate, update: &leaf})
	propose(carol.group, &proposal{typ: proposalAdd, add: &add})
	if n := len(alice.group.pending); n != 2 {
		t.Fatalf("%d proposals pending, want 2", n)
	}

	refuseBob = true
	sc, err := alice.group.Commit(CommitOptions{IncludePending: true})
	if err != nil {
		t.Fatalf("Commit with IncludePending over an update that is no longer accepted: %v", err)
	}
	ch := sc.Changes()
	if len(ch.Added) != 1 || string(ch.Added[0].Credential.Identity) != "dave" {
		t.Errorf("the commit adds %v, want dave", ch.Added)
	}
	for _, p := range ch.Proposals {
		if p.Kind == ProposalUpdate {
			t.Error("the commit covers bob's update")
		}
	}
}

// An external sender's index is compared as a uint32, so an index of 2^31
// or more is refused by a member and by a delivery service on a platform
// where int has 32 bits too, instead of passing the bound check as a
// negative number and indexing past the list.
func TestAnExternalSenderIndexPastTheListIsRefused(t *testing.T) {
	server, err := GenerateSignatureKey(testSuite)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicHandshake: true}
	alice, bob := newClient(t, testSuite, "alice"), newClient(t, testSuite, "bob")
	ext := ExternalSendersExtension([]ExternalSender{{SignatureKey: server.PublicKey(), Credential: BasicCredential([]byte("server"))}})
	alice.group, err = CreateGroup(randomID(t), alice.signer, alice.cred, CreateOptions{Extensions: []Extension{ext}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := alice.group.Commit(CommitOptions{Add: []*KeyPackage{bob.kp}})
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.group.Merge(sc); err != nil {
		t.Fatal(err)
	}
	gi, err := alice.group.GroupInfo(GroupInfoOptions{RatchetTree: true})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := NewPublicGroup(gi, JoinOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	g := alice.group
	for _, idx := range []uint32{1, 1 << 31, 1<<31 + 1, ^uint32(0)} {
		msg, err := ProposeExternalRemove(server, g.GroupID(), g.Epoch(), idx, 1)
		if err != nil {
			t.Fatal(err)
		}
		for name, process := range map[string]func([]byte) (*Message, error){"Group": g.Process, "PublicGroup": ds.Process} {
			err := noPanic(t, fmt.Sprintf("%s.Process of sender %d", name, idx), func() error { _, err := process(msg); return err })
			wantErrContaining(t, fmt.Sprintf("%s, external sender %d", name, idx), err, "no external sender")
		}
	}
}

// A commit or a Welcome that names more PSKs than the uint16 count and
// index of PSKLabel hold is refused, where the counts would wrap and give
// two PSKs the same index.
func TestMoreThan65535PSKsAreRefused(t *testing.T) {
	alice, _ := pair(t, Config{})
	g := alice.group
	committer := sender{typ: senderMember, index: g.priv.leaf}
	psks := make(PSKs)
	ids := make([]preSharedKeyID, 0, maxPSKs+1)
	var props []resolvedProposal
	for i := range maxPSKs + 1 {
		id := binary.BigEndian.AppendUint32(nil, uint32(i))
		psks[string(id)] = bytes.Repeat([]byte{1}, g.s.nh)
		pid := preSharedKeyID{typ: pskExternal, id: id, nonce: make([]byte, g.s.nh)}
		ids = append(ids, pid)
		props = append(props, resolvedProposal{p: &proposal{typ: proposalPSK, psk: pid}, sender: committer})
	}
	g.cfg.PSKs = psks

	if _, err := g.applyProposals(&g.cfg, props[:maxPSKs], committer); err != nil {
		t.Errorf("a commit with %d PSKs: %v", maxPSKs, err)
	}
	_, err := g.applyProposals(&g.cfg, props, committer)
	wantErrContaining(t, "a commit with one PSK too many", err, "PSKs")

	// A Welcome's group secrets, and a commit received, derive the secret
	// from the same list.
	_, err = g.pskSecret(ids)
	wantErrContaining(t, "the secret of one PSK too many", err, "PSKs")
}
