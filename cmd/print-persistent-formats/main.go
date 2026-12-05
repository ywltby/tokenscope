// Command print-persistent-formats prints the values embedded in release metadata.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/ywltby/tokenscope/internal/core/persistentformat"
)

func run(w io.Writer) error {
	_, err := fmt.Fprintln(w, persistentformat.Current().ToJSON())
	return err
}

func main() {
	if err := run(os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
