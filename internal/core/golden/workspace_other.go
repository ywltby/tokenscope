//go:build !windows

package golden

import "errors"

func writeFixtureJunction(link, target string) error {
	return errors.New("golden junction fixtures require Windows")
}
