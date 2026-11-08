# Security

## Reporting a vulnerability

Report one privately, through
[GitHub's private vulnerability reporting](https://github.com/latere-ai/sdk-go/security/advisories/new)
or by email to security@latere.ai. Do not open a public issue for it. The
[organization's security policy](https://github.com/latere-ai/.github/blob/main/SECURITY.md)
sets the response times, how disclosure works, and the safe harbor for
research done in good faith. A problem in the Latere API or the sign-in
service itself, rather than in this SDK, is welcome through the same
channels.

The SDK is before v1.0.0, so there is one release line: a fix ships in the
next release, and the [changelog](CHANGELOG.md) says which release has it.
Upgrade to the newest version to receive it.

## What is protected

The SDK runs inside your program, with its permissions. It holds your key
or a person's sign-in, and in a conversation between people, their
devices' keys. What it reads can come from places you do not control: an
answer or a redirect from a server or proxy that misbehaves, a link the API
hands back, an id your program takes from a link or a form, and in a
conversation, every other member's device and the delivery service that
carries their messages. Against them, the SDK commits to the following,
and the named tests check each property. Each test is named as
`package.Test`.

| Property | Tests |
|---|---|
| A request that carries a credential never follows a redirect from https to http, and a redirect that leaves the request's scheme, host and port drops `Authorization`. The key and actor token exchanges follow the same rule. `signin`'s token, device authorization, revocation and userinfo calls follow no redirect at all. | `latere.TestARedirectFromHTTPSToHTTPIsRefusedAndKeepsTheTokenHome`, `latere.TestARedirectToAnotherPortDropsTheCredential`, `latere.TestTokenExchangesRefuseARedirectFromHTTPSToHTTP`, `signin.TestTheTokenCallsDoNotFollowARedirect`, `signin.TestUserInfoDoesNotFollowARedirect` |
| A signed storage link is fetched without your credential, over https only (http only when the API itself is reached over http), and one link deep. Its query, which holds the signature, never appears in an error. | `latere.TestSignedURLGoesThereWithoutTheCredential`, `latere.TestASignedURLsQueryNeverReachesAnError`, `storage.TestReadFileFollowsALargeFileToObjectStorage`, `storage.TestReadFileFollowsOneLinkAndNoMore`, `storage.TestGetDownloadURLRefusesALinkThatIsNotHTTPS` |
| A share link's token in a path is named `{token}` in every error the call returns, the address a network error quotes included. | `latere.TestASecretPathParameterNeverReachesAnError`, `agents.TestASharedReadErrorNeverNamesTheToken`, `web.TestASharedImageErrorNeverNamesTheToken` |
| An id, slug or token is escaped into a single path segment, a `/` included, and a segment of `.` or `..`, percent-encoded or not, is refused before anything is sent. An id taken from a link or a form cannot move a call to another route. | `latere.TestAPathWithADotSegmentIsRefusedUnsent`, `memory.TestARefAddressesItsScope`, `agents.TestGetAgent`, `messaging.TestCalls` |
| A client made without credentials sends none, and a call to a route that reads none carries none. | `latere.TestWithoutCredentialsSendsNone`, `latere.TestAnAnonymousRequestCarriesNoCredential` |
| A POST without an idempotency key is not sent again after a failure, and the calls the `latere` package documentation lists as sent once are sent once. | `latere.TestDoesNotRetryAPostWithoutAKey`, `latere.TestTheRetryRule`, `latere.TestTheCallsSentOnceAndThePatchesRetried` |
| An error body is read up to 64 KiB, and an event stream's frame up to 16 MiB as a whole; past either, the call ends with an error. | `latere.TestATruncatedErrorKeepsItsCode`, `sse.TestAnEventOverTheLimitEndsTheStream` |
| `latere.ReadUnverifiedClaims` never quotes the token or a claim in its error. | `latere.TestReadUnverifiedClaimsRefuses` |
| The browser sign-in sends a PKCE S256 challenge and checks `state`. A refresh token the service rotates is used for the next call even when saving it fails. | `signin.TestBrowserSignsIn`, `signin.TestAFailedSaveKeepsTheRotatedRefreshToken` |
| A sealed file or history bundle that is cut, reordered, extended, altered, of another version or under another key does not open, and the construction is pinned to a fixed vector. `messaging.OpenAttachment` writes no more than the attachment's declared size and refuses a file of another digest or size. | `messaging.TestAttachmentRefuses`, `messaging.TestStreamVector`, `messaging.TestOpenAttachmentStopsAtTheDeclaredSize` |
| A message's payload has one encoding, and a file's name in it is one path segment with no control or format characters. | `messaging.TestPayloadOneEncoding`, `messaging.TestAttachmentNamesAndPlaces`, `attachment.TestValidate` |
| A conversation's membership rules are checked alike by the member who commits, by the delivery service and by every other member: only an owner adds a person, a person adds only their own devices, each added device matches its directory record, the service removes only revoked devices, and a one-on-one never takes a third person. | `messaging.TestOnlyOwnersAddPeople`, `messaging.TestOwnDevices`, `messaging.TestAddChecksTheDirectory`, `messaging.TestServiceRemoves`, `messaging.TestOneOnOne` |
| A device does not join a group that the delivery service made, or that Latere's own member made or last signed, and a joiner reads only the history the invitation names. | `messaging.TestServiceForgesAWholeGroup`, `messaging.TestLatereMakesNoGroup`, `messaging.TestForgedJoinerNotice` |
| A history entry of another conversation, another sender or another key, or with changed bytes, does not verify. | `messaging.TestVerifyEntryRefuses`, `messaging.TestLatereEntryVerifiesWithItsAttestation` |
| A directory record needs the signatures of both the person and the device, a flood of revocations does not hide a real one, and a key of small order is refused. | `messaging.TestDirectoryPossession`, `messaging.TestRevocationFlood`, `messaging.TestSmallOrderKeyRefused` |
| A person's backup key opens only with their recovery key, and a copy sent to a new device opens only on that device and only from a device that approved it. | `messaging.TestBackupKeyWrap`, `messaging.TestBackupKeyTransfer`, `messaging.TestForgedRootApprovesNoBackupKey` |
| `mls` computes what the MLS working group's test vectors hold for suites 1, 2, 5 and 7: the key schedule, the secret tree, tree hashes, message protection, and a passive client following the vectors' commits. | `mls.TestVectorsKeySchedule`, `mls.TestVectorsSecretTree`, `mls.TestVectorsTreeValidation`, `mls.TestVectorsMessageProtection`, `mls.TestVectorsPassiveClientHandlingCommit` |
| Any flipped byte of a private message is refused. A message opens once, also after the group is saved and restored, and a ratchet more than `mls.MaxForwardGenerations` ahead is refused. | `mls.TestTamperedMessages`, `mls.TestGroupLifecycle`, `mls.TestStateRoundTrip`, `mls.TestRatchetLimits` |
| A removed member keeps no secret, and the encryption secret is gone once it seeds the secret tree. | `mls.TestRemovalDeletesSecrets`, `mls.TestEncryptionSecretDeleted` |
| Each sender sends only what its kind may, a proposal from outside the group is refused unless the application accepts it, and RFC 9420's rules for a commit's proposals are each enforced. | `mls.TestPublicMessageSenders`, `mls.TestProposalsFromOutside`, `mls.TestCommitRules`, `mls.TestApplyProposalsRefusals` |
| A key package or leaf that fails its own checks is refused, a signature key or X25519 encryption key of small order among them, and so is a commit's path key of small order. A vector longer than the bytes that remain, and a value the encoder would not write, are refused when read. | `mls.TestKeyPackageSelfChecks`, `mls.TestLeafSelfChecks`, `mls.TestSmallOrderSignatureKey`, `mls.TestX25519KeysOfSmallOrderAreRefused`, `mls.TestACommitPathKeyOfSmallOrderIsRefused`, `mls.TestReaderRefusals`, `mls.TestDecodingRefusals` |
| A leaf index past the tree names no member: a commit, proposal, sender or joined tree that names one is refused. | `mls.TestALeafIndexPastTheTreeNamesNoMember`, `mls.TestACommitFromALeafAliasIsRefused`, `mls.TestAnExternalRemoveOfALeafAliasIsRefused`, `mls.TestUnmergedLeafPastTheTreeIsRefused` |
| The checks over the lists in a commit, a key package or a tree take time that grows with their length, not with its square. | `mls.TestPSKDuplicateCheckScalesLinearly`, `mls.TestLeafExtensionChecksScaleLinearly`, `mls.TestUnmergedLeafChecksScaleLinearly` |

## What is not defended

- **The address you configure.** `WithBaseURL`, `LATERE_BASE_URL` and
  `WithIssuer` send your key or token to the address they name, over
  plain http if it says http. Point them only at an installation you
  trust.
- **What the API answers.** Addresses an answer carries, such as a share
  link, a payment page or a connection's sign-in page, are handed to you
  as they came; your program decides whether to open them. A refused
  call's `*latere.Error` quotes the service's message and body as sent.
- **Sizes of a successful answer.** An answer read whole through
  `Config.Do` has no size limit, and a model's answer is read up to
  64 MiB.
- **A quiet stream.** A stream has no idle timeout: a connection that
  stops sending, keepalives included, is held until its context ends.
- **What your program logs.** `Hooks` see every request, `Authorization`
  included, and parameter types hold what you put in them, such as a
  connection's credential or a connector's client secret. The SDK redacts
  only its own errors. A `messaging.RecoveryKey` prints its secret as its
  `String`, and a `messaging.BackupKey` formats as its bytes, so neither
  is ever formatted into a log.
- **Where a sign-in is kept.** `signin` writes nothing: the `save`
  function you pass decides where a refresh token lives and how it is
  protected. It does not verify the ID token, it uses the endpoints the
  sign-in service's discovery document names without comparing that
  document's issuer, and the browser flow's loopback listener waits until
  its context ends.
- **Received sizes in a conversation.** `mls` takes input of any size in
  `Process`, `ParseKeyPackage`, `JoinGroup` and `NewPublicGroup`, and
  decoding can allocate many times the size of what it reads. Bound what
  your program receives before passing it on.
- **What the delivery service checks.** `mls.PublicGroup` checks no
  membership tag, confirmation tag or number of encrypted path secrets, so a member
  can get a commit past the service that the other members then refuse. A
  removed member applies its own removal without the confirmation tag.
  Proposals pending in an epoch have no bound, and any one of them holds
  back `Encrypt` until a commit.
- **Late and restored state.** A message of an earlier epoch cannot be
  read once the next commit is applied. Restoring an older copy of a
  group's state reuses keys and nonces, so a program keeps only the
  newest. Secrets are dropped from memory, not overwritten.
- **A delivery service's power over history.** The messaging service can
  withhold, replay or roll back a person's backup records and their
  index; a record is bound to its id, and `VerifyEntry` catches one moved
  to another conversation. Replacing the recovery key does not change the
  backup key, so an old recovery key and an old wrapped copy still open
  the backup until the backup key is replaced.
- **Repeated messaging calls.** `Send`, `ClaimKeyPackages`,
  `PublishKeyPackages` and `CreateConversation` are sent again after a
  502 or 504, which a gateway can answer after the service acted, so a
  key package published twice can be handed out twice.
- **What a credential and a message mean.** Which credentials a group
  accepts is the program's to decide in `mls`: with no `CheckCredential`
  every credential passes. In `messaging`, the ids a message names, who
  may edit or delete a message, a reaction's text, a file's media type
  and preview, and the time a sender's device claims are the app's to
  check, and so is that a joined group's id matches the invitation's
  conversation. An attachment's name is checked for path and control
  characters, not for names a particular file system reserves.
- **Keys at rest.** A member's group state, which `mls.Group`'s
  `MarshalBinary` encodes with its private keys, its signing key, the
  backup key and the revocations a program passes to
  `messaging.NewDirectory`, which are taken without checking their
  signatures, are the program's to store and protect on the device.

## Audit

The SDK has had no external security audit. `mls` and `messaging` are
cryptography written for this SDK, on the Go standard library's
primitives, and neither has been audited. `mls` is checked against the
MLS working group's test vectors in `mls/testdata`. They hold valid input
only, and no other MLS implementation is tested against what `mls` writes,
so the checks a receiver must make on invalid input rest on the tests
named above.

## Supply chain

The SDK ships as source: a program adds it with `go get`, and the Go tools
check the module against the [checksum database](https://sum.golang.org),
so a published version cannot change. A release is a version tag on `main`
with its section of the changelog as its notes. The main module requires
no other module; the gate's tools live in a module of their own under
`internal/gate`, which a program that imports the SDK never downloads. CI
runs `govulncheck` on each push that changes Go code. To check what you
have:

```sh
go mod verify
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```
