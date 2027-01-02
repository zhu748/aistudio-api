package mozjs

/*
#include <stddef.h>
#include <stdint.h>
size_t mz_gzip_bound(size_t len);
size_t mz_gzip(const uint8_t* input, size_t len, uint8_t* out, size_t cap);
*/
import "C"

import (
	"bytes"
	"math"
	"sync"
	"unsafe"
)

var gzipBuffers sync.Pool

// Gzip 经 libjsrust 内置 zlib-rs 输出与 Windows 版 Firefox CompressionStream("gzip") 逐字节一致的结果
// 固定将 gzip 头偏移 9 的 OS 字节设为 Windows 的 10，可并发调用
func Gzip(data []byte) []byte {
	boundRaw := C.mz_gzip_bound(C.size_t(len(data)))
	if boundRaw == 0 || boundRaw > math.MaxInt32 {
		return nil
	}
	bound := int(boundRaw)
	buffer, _ := gzipBuffers.Get().(*[]byte)
	if buffer == nil || cap(*buffer) < bound {
		created := make([]byte, bound)
		buffer = &created
	}
	defer gzipBuffers.Put(buffer)
	out := (*buffer)[:bound]
	var input *C.uint8_t
	if len(data) > 0 {
		input = (*C.uint8_t)(unsafe.Pointer(&data[0]))
	}
	writtenRaw := C.mz_gzip(input, C.size_t(len(data)), (*C.uint8_t)(unsafe.Pointer(&out[0])), C.size_t(len(out)))
	if writtenRaw < 10 || writtenRaw > C.size_t(len(out)) {
		return nil
	}
	written := int(writtenRaw)
	out[9] = 10
	return bytes.Clone(out[:written])
}
