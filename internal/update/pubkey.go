package update

// publicKeyB64 is the base64 ed25519 public key that signs checksums.txt of
// every release. Override for tests with
// -ldflags "-X github.com/cristiansteib/hearthctl/internal/update.publicKeyB64=...".
var publicKeyB64 = "5rv20NORJGR9unm81pVjBpvulfFASPzc8riT6DKRFJU="
