package main

import "errors"

func checkUpdateAccess(string, string) error { return errors.ErrUnsupported }
