package magnet

import "fmt"

const Size = 20

// 20-byte SHA1 hash used for info and pieces.
type T [Size]byte

func (t T) String() string {
	return t.HexString()
}

func (t T) HexString() string {
	return fmt.Sprintf("%x", t[:])
}
