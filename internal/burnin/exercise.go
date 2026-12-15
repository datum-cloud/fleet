package burnin

import (
	"crypto/sha256"
	"encoding/hex"

	"go.datum.net/fleet/internal/httpsboot"
)

const blockBytes = int(httpsboot.BurnInBlockBytes)

// patternDigests are the SHA-256 of the two blocks the workload writes: the
// byte at offset o is (o ^ o>>8 ^ mask) & 255 over 64 KiB, repeated to one
// block, for the masks 0x55 and 0xaa.
var patternDigests = [2]string{
	"a841a9c93c8875c974f8da0a8c60322bd6b490ba46376f6301bc54836373c244",
	"bb95f52e348e817e9a70158e02f72cca70797c464d667182688637e035ad54f0",
}

type pattern struct {
	block  []byte
	digest [sha256.Size]byte
}

var patterns = func() [2]pattern {
	var out [2]pattern
	for n, mask := range [2]int{0x55, 0xaa} {
		block := make([]byte, blockBytes)
		for offset := range block {
			at := offset & 0xffff
			block[offset] = byte(at ^ at>>8 ^ mask)
		}
		out[n] = pattern{block: block, digest: sha256.Sum256(block)}
		if hex.EncodeToString(out[n].digest[:]) != patternDigests[n] {
			panic("burnin: a pattern does not have its known digest")
		}
	}
	return out
}()

// exercise fills memory with each pattern in turn and reads every block
// back by its SHA-256, pass after pass, until expired says the run's time is
// up; a pass always completes first. It returns at the first block that
// reads back differently, with intact false. stopped ends it early without
// a result. tamper, in tests, runs after each fill.
func exercise(memory []byte, expired, stopped func() bool, tamper func(pass int64, memory []byte)) result {
	var passes int64
	for {
		for _, pattern := range patterns {
			for offset := 0; offset+blockBytes <= len(memory); offset += blockBytes {
				if stopped() {
					return result{passes: passes}
				}
				copy(memory[offset:offset+blockBytes], pattern.block)
			}
			if tamper != nil {
				tamper(passes, memory)
			}
			for offset := 0; offset+blockBytes <= len(memory); offset += blockBytes {
				if stopped() {
					return result{passes: passes}
				}
				if sha256.Sum256(memory[offset:offset+blockBytes]) != pattern.digest {
					return result{passes: passes, finished: true}
				}
			}
		}
		passes++
		if expired() {
			return result{passes: passes, intact: true, finished: true}
		}
	}
}
