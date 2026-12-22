//go:build !unix

package term

func syncDir(_ string) error {
	return nil
}
