package main

import "errors"

func preflight(_, _, _ string) error {
	return errors.New("the snapshot mount checks require Linux")
}
