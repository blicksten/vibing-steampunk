package lint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// Version is the pinned release of zabaplint-go.
const Version = "v0.5.2"

// releasePage is where the program is downloaded from.
const releasePage = "github.com/oisee/abapiti/releases"

// pins holds the sha256 of each release asset, by GOOS/GOARCH, as listed in
// the release's SHA256SUMS.
var pins = map[string]string{
	"darwin/amd64":  "4a95d4facb7abf27838a23872e58562833e0d2b42ac3c128241d40f7b5fc8f31",
	"darwin/arm64":  "94a9949c0dca216768c554aa8d94dda0636ee881a7653a9f016d21d5852c0a9c",
	"linux/amd64":   "9fda4b46b6c78081996606e488c27b44d0b143ad26f75093dc36620a98969bbc",
	"linux/arm64":   "d346b46c884618ada1185a10e68e594187acdcb9bd7b001e4aef8816006184ee",
	"windows/amd64": "bdc17c7124eb40cb6798ef6d62686a9ce05d8bea2d70297fc2796948f9502dbf",
	"windows/arm64": "dfb802bdea2bea7ee971be5b413404fe312b422d87d368096e7b897917922cfb",
}

// assetName is the name of the release asset for a platform.
func assetName(goos, goarch string) string {
	name := "zabaplint-go-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// verifyHash refuses a file whose sha256 differs from want.
func verifyHash(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("lint: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("lint: reading %s: %w", path, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%w: %s has sha256 %s, expected %s (zabaplint-go %s)", ErrHashMismatch, path, got, want, Version)
	}
	return nil
}
