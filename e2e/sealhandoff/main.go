// Command sealhandoff seals a key for a page the way KyIdentity does, for the browser tests: the browser
// module only opens. It reads {public, info, aad, secret} (base64) from stdin and writes the packet as base64url.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"

	"github.com/Busnes-app/ky-primitives/xwing"
)

func main() {
	log.SetFlags(0)
	var in struct{ Public, Info, AAD, Secret []byte }
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		log.Fatal(err)
	}
	public, err := xwing.ParsePublicKey(in.Public)
	if err != nil {
		log.Fatal(err)
	}
	packet, err := xwing.Seal(public, in.Info, in.AAD, in.Secret)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(base64.RawURLEncoding.EncodeToString(packet))
}
