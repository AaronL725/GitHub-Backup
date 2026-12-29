package core

import "regexp"

var releasePath = regexp.MustCompile("^releases/[1-9][0-9]*/[1-9][0-9]*[.]bin$")

func ReleasePath(rel string) bool { return releasePath.MatchString(rel) }
