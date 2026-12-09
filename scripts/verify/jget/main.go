// Command jget prints the JSON value at a path of a JSON file, compacted, or
// nothing when the path doesn't exist. Paths use gjson syntax, such as
// turns.#.n. Used by: scripts/custom-verify.sh (reqlog-api smoke), to compare
// the API's answers with the fixture's expected.json without jq.
//
//	jget <file> <path>
package main

import (
	"bytes"
	"fmt"
	"os"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: jget <file> <path>")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "jget:", err)
		os.Exit(1)
	}
	v := ojson.GetBytes(data, os.Args[2])
	if !v.Exists() {
		return
	}
	var out bytes.Buffer
	if err = json.Compact(&out, []byte(v.Raw)); err != nil {
		fmt.Fprintln(os.Stderr, "jget:", err)
		os.Exit(1)
	}
	fmt.Println(out.String())
}
