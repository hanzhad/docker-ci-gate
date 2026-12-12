//go:build !unix

package control

func isStaleUnixSocketErr(error) bool {
	return false
}
