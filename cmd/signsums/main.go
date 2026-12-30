// Command signsums signs or verifies a release SHA256SUMS manifest.
//
//	signsums sign <SHA256SUMS>    key: env KAZOO_RELEASE_SIGNING_KEY (base64 seed); writes <SHA256SUMS>.sig
//	signsums verify <SHA256SUMS>  checks <SHA256SUMS>.sig against the key compiled into Kazoo
//
// Used by the release job in .github/workflows/build.yml. The key is never
// printed.
package main

import (
	"fmt"
	"os"

	"kazoo/internal/releasesig"
)

func main() {
	if len(os.Args) != 3 {
		fail("usage: signsums sign|verify <SHA256SUMS>")
	}
	path := os.Args[2]
	manifest, err := os.ReadFile(path)
	if err != nil {
		fail(err.Error())
	}
	if len(releasesig.ParseManifest(manifest)) == 0 {
		fail(path + " has no checksum entries")
	}
	switch os.Args[1] {
	case "sign":
		seed := os.Getenv("KAZOO_RELEASE_SIGNING_KEY")
		if seed == "" {
			fail("KAZOO_RELEASE_SIGNING_KEY is not set")
		}
		sig, err := releasesig.Sign(seed, manifest)
		if err != nil {
			fail("signing failed: " + err.Error())
		}
		if err := os.WriteFile(path+".sig", []byte(sig), 0o644); err != nil {
			fail(err.Error())
		}
		fmt.Println("signed", path)
	case "verify":
		sig, err := os.ReadFile(path + ".sig")
		if err != nil {
			fail(err.Error())
		}
		if err := releasesig.Verify(releasesig.PublicKey, manifest, sig); err != nil {
			fail("verification failed: " + err.Error())
		}
		fmt.Println("verified", path, "against the embedded release key")
	default:
		fail("unknown command " + os.Args[1])
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "signsums:", msg)
	os.Exit(1)
}
