// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"

	"latere.ai/x/sdk-go/internal/ed25519key"
	"latere.ai/x/sdk-go/mls"
)

// A message leaves its group, into a history share for a new member,
// into its reader's backup or into a report, as an Entry: the message as
// its sender signed it, with the group context of its epoch, and the
// sender's credential and key. Whoever holds an entry checks it without
// the group: the signature over the content and that context, and that
// the key is the sender's device in the directory.

// Entry is one message in the form that verifies outside its group.
type Entry struct {
	// Signed is the message as mls.Message.Signed returns it: the framed
	// content, the group context of its epoch and the signature.
	Signed []byte
	// Sender is who the sender's leaf named.
	Sender Identity
	// SignatureKey is the key of the sender's leaf.
	SignatureKey []byte
	// Attestation is, for a message from Latere's member, its leaf's
	// attestation, which NewEntryIn copies.
	Attestation []byte
}

// NewEntry is the entry of a message Process returned, from the member
// who sent it. A message from Latere's member needs its leaf's
// attestation, which the message does not carry: for one, NewEntry
// returns an error that names NewEntryIn, which builds the entry from the
// group that holds the sender's leaf.
func NewEntry(m *mls.Message) (Entry, error) {
	e, id, err := newEntry(m)
	if err != nil {
		return Entry{}, err
	}
	if id.Latere() {
		return Entry{}, errors.New("messaging: a message from Latere's member needs its leaf's attestation; build its entry with NewEntryIn")
	}
	return e, nil
}

// NewEntryIn is the entry of a message Process returned, from the member
// who sent it, built with the group that processed it. For a message from
// Latere's member it copies the attestation from the sender's leaf, so the
// entry verifies with CheckLatere; for any other it is the entry NewEntry
// makes. Call it with the group at the epoch the message was processed
// in, before a later commit changes the sender's leaf. It returns an error
// when the group has no leaf for the sender with the message's credential
// and key, or when Latere's leaf carries no attestation.
func NewEntryIn(g Group, m *mls.Message) (Entry, error) {
	e, id, err := newEntry(m)
	if err != nil {
		return Entry{}, err
	}
	if !id.Latere() {
		return e, nil
	}
	for _, l := range g.Members() {
		if l.Leaf != m.Sender.Leaf {
			continue
		}
		if !bytes.Equal(l.SignatureKey, m.Sender.SignatureKey) || !bytes.Equal(l.Credential.Identity, m.Sender.Credential.Identity) {
			break
		}
		for _, x := range l.Extensions {
			if x.Type == AttestationExtension {
				e.Attestation = bytes.Clone(x.Data)
				return e, nil
			}
		}
		return Entry{}, errors.New("messaging: Latere's member carries no attestation")
	}
	return Entry{}, errors.New("messaging: the group has no leaf for the message's sender")
}

func newEntry(m *mls.Message) (Entry, Identity, error) {
	if m.Kind != mls.MessageApplication || m.Sender.Kind != mls.SenderMember {
		return Entry{}, Identity{}, errors.New("messaging: only a member's application message is shared")
	}
	id, err := ParseCredential(m.Sender.Credential)
	if err != nil {
		return Entry{}, Identity{}, err
	}
	return Entry{Signed: bytes.Clone(m.Signed), Sender: id, SignatureKey: bytes.Clone(m.Sender.SignatureKey)}, id, nil
}

const entryVersion = 1

// Bytes encodes the entry.
func (e Entry) Bytes() []byte {
	return encode(func(w *writer) {
		w.u8(entryVersion)
		w.vec32(e.Signed)
		w.vec32([]byte(e.Sender.String()))
		w.vec32(e.SignatureKey)
		w.vec32(e.Attestation)
	})
}

// ParseEntry decodes an entry Bytes encoded.
func ParseEntry(b []byte) (Entry, error) {
	r := &reader{b: b}
	if v := r.u8(); r.err == nil && v != entryVersion {
		return Entry{}, fmt.Errorf("%w: entry version %d", errFormat, v)
	}
	e := Entry{Signed: bytes.Clone(r.vec32())}
	sender := r.vec32()
	e.SignatureKey = bytes.Clone(r.vec32())
	if a := r.vec32(); len(a) > 0 {
		e.Attestation = bytes.Clone(a)
	}
	if err := r.done(); err != nil {
		return Entry{}, err
	}
	id, err := ParseCredential(mls.BasicCredential(sender))
	if err != nil {
		return Entry{}, err
	}
	e.Sender = id
	return e, nil
}

// SharedMessage is an entry that verified.
type SharedMessage struct {
	Sender  Identity
	Epoch   uint64
	Payload Payload
	// Entry is the entry it came from, to keep or pass on.
	Entry Entry
}

// KeyCheck decides whether a key is the key of a sender: for a device,
// that its person's directory lists the device with that key; for
// Latere's member, that its attestation verifies. Directory.CheckMember
// and CheckLatere do each.
type KeyCheck func(sender Identity, signatureKey, attestation []byte) error

// VerifyEntry checks an entry of the group's conversation: that its
// signature verifies over its content and its epoch's group context for
// this group in the suite of conversations, that check accepts the key for
// the sender, and that the payload parses.
func VerifyEntry(e Entry, groupID []byte, check KeyCheck) (*SharedMessage, error) {
	if len(e.SignatureKey) != ed25519.PublicKeySize || ed25519key.SmallOrder(e.SignatureKey) {
		return nil, errors.New("messaging: an entry's key is an Ed25519 key not of small order")
	}
	sc, err := mls.VerifySignedContent(e.Signed, e.SignatureKey)
	if err != nil {
		return nil, err
	}
	if err := CheckSuite(sc.CipherSuite); err != nil {
		return nil, err
	}
	if !bytes.Equal(sc.GroupID, groupID) {
		return nil, errors.New("messaging: entry is from another conversation")
	}
	if err := check(e.Sender, e.SignatureKey, e.Attestation); err != nil {
		return nil, err
	}
	p, err := ParsePayload(sc.ApplicationData)
	if err != nil {
		return nil, err
	}
	return &SharedMessage{Sender: e.Sender, Epoch: sc.Epoch, Payload: p, Entry: e}, nil
}

// MaxBundleBytes is the most a sealed history bundle takes.
const MaxBundleBytes = 64 << 20

// bundleVersion is the first byte of a bundle's plaintext.
const bundleVersion = 1

// BundleKeySize is the size of the key a bundle is sealed under.
const BundleKeySize = StreamKeySize

// SealedBundle is a history bundle sealed under a fresh key, for the
// sharer to upload and the new member to fetch.
type SealedBundle struct {
	// Ciphertext is what is uploaded.
	Ciphertext []byte
	// Key is the key it is sealed under, which only the history notice
	// carries, sealed to each new member.
	Key []byte
	// Digest is the SHA-256 of Ciphertext.
	Digest []byte
}

// SealBundle seals entries as a history bundle under a fresh key, as a
// stream (see ChunkBytes), so a bundle cut short or reordered does not
// open.
func SealBundle(entries []Entry) (*SealedBundle, error) {
	plain := encode(func(w *writer) {
		w.u8(bundleVersion)
		for _, e := range entries {
			w.vec32(e.Bytes())
		}
	})
	if SealedSize(int64(len(plain))) > MaxBundleBytes {
		return nil, fmt.Errorf("messaging: a history bundle is at most %d bytes", MaxBundleBytes)
	}
	key := make([]byte, BundleKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	out, err := sealBytes(key, bundleInfo, plain, MaxBundleBytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(out)
	return &SealedBundle{Ciphertext: out, Key: key, Digest: sum[:]}, nil
}

// OpenBundle checks a fetched bundle against the digest its notice gave
// and opens it with the notice's key, returning its entries unverified;
// VerifyEntry checks each.
func OpenBundle(ciphertext, key, digest []byte) ([]Entry, error) {
	if len(ciphertext) > MaxBundleBytes {
		return nil, fmt.Errorf("messaging: a history bundle is at most %d bytes", MaxBundleBytes)
	}
	sum := sha256.Sum256(ciphertext)
	if !bytes.Equal(sum[:], digest) {
		return nil, errors.New("messaging: history bundle does not match its digest")
	}
	if len(key) != BundleKeySize {
		return nil, ErrSealed
	}
	plain, err := openBytes(key, bundleInfo, ciphertext, MaxBundleBytes)
	if err != nil {
		return nil, err
	}
	r := &reader{b: plain}
	if v := r.u8(); r.err == nil && v != bundleVersion {
		return nil, fmt.Errorf("%w: bundle version %d", errFormat, v)
	}
	var entries []Entry
	for r.err == nil && len(r.b) > 0 {
		e, err := ParseEntry(r.vec32())
		if r.err != nil {
			break
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := r.done(); err != nil {
		return nil, err
	}
	return entries, nil
}
