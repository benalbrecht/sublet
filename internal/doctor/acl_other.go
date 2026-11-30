//go:build !linux

package doctor

func defaultHasDefaultACL(string) (bool, error) {
	return false, nil
}
