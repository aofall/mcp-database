//go:build darwin

/*
 * Compatible code, free for everyone
 */

package security

import "errors"

var errThirdPartCipherUnsupported = errors.New("dm/security: third-party cipher plugins are not supported on darwin")

func initThirdPartCipher(string) error {
	return errThirdPartCipherUnsupported
}

func cipherGetCount() int {
	panic(errThirdPartCipherUnsupported)
}

func cipherGetInfo(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) {
	panic(errThirdPartCipherUnsupported)
}

func cipherEncryptInit(uintptr, uintptr, uintptr, uintptr) {
	panic(errThirdPartCipherUnsupported)
}

func cipherGetCipherTextSize(uintptr, uintptr, uintptr) uintptr {
	panic(errThirdPartCipherUnsupported)
}

func cipherEncrypt(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr {
	panic(errThirdPartCipherUnsupported)
}

func cipherClean(uintptr, uintptr) {
	panic(errThirdPartCipherUnsupported)
}

func cipherDecryptInit(uintptr, uintptr, uintptr, uintptr) {
	panic(errThirdPartCipherUnsupported)
}

func cipherDecrypt(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr {
	panic(errThirdPartCipherUnsupported)
}
