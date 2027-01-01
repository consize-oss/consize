// Command commongen builds internal/password/common.txt from public lists of
// breached passwords. Run it with: go generate ./internal/password
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/password"
)

const revision = "f79c915b715cd42f08358999605e04fa0874dfe3"

// Each file is pinned by revision and SHA-256 digest, so the result is
// reproducible.
var sources = []struct{ sha256, file string }{
	{"424a3e03a17df0a2bc2b3ca749d81b04e79d59cb7aeec8876a5a3f308d0caf51", "xato-net-10-million-passwords-1000000.txt"},
	{"e9a88f67aafe65496682dc374559ee714e978bee50314767494c3e37a18c9fc8", "Pwdb_top-1000000.txt"},
}

func main() {
	client := &http.Client{Timeout: 2 * time.Minute}
	entries := map[string]bool{}
	for _, source := range sources {
		raw, err := fetch(client, "https://raw.githubusercontent.com/danielmiessler/SecLists/"+revision+"/Passwords/Common-Credentials/"+source.file)
		if err != nil {
			log.Fatal(err)
		}
		if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != source.sha256 {
			log.Fatalf("%s does not match its recorded digest", source.file)
		}
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		for scanner.Scan() {
			// The length rule already refuses anything shorter.
			if password.Length(scanner.Text()) >= password.MinLength {
				entries[password.CommonKey(scanner.Text())] = true
			}
		}
		if err := scanner.Err(); err != nil {
			log.Fatal(err)
		}
	}
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if err := os.WriteFile("common.txt", []byte(strings.Join(keys, "\n")+"\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(keys), "entries")
}

func fetch(client *http.Client, url string) ([]byte, error) {
	response, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, 64<<20))
}
