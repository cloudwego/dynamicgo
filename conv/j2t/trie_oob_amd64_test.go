/**
 * Copyright 2026 CloudWeGo Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package j2t

// Verification for an out-of-bounds read in native trie_get (native/map.c):
//
//	uint8_t j = ascii2int(key->buf[i]);
//	if (j > fs.len) return NULL;               // Go version uses >=
//	TrieNode *fp = (TrieNode *)(fs.buf + j * SIZE_TRIE_NODE);
//
// When j == len(Index), fp points one TrieNode past the end of the Index
// backing array, and its first word is dereferenced as *[]Pair.
//
// All tests below assert the CORRECT behaviour, so they FAIL while the bug
// exists and pass once trie_get uses `j >= fs.len`.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/cloudwego/dynamicgo/conv"
	"github.com/cloudwego/dynamicgo/internal/caching"
	"github.com/cloudwego/dynamicgo/thrift"
)

const (
	trieOOBChildEnv = "DGO_TRIE_OOB_CHILD"
	trieOOBSprayEnv = "DGO_TRIE_OOB_SPRAY"
)

// keep forged memory alive for the whole process
var trieOOBKeep []interface{}

func trieOOBStruct(t testing.TB, fields []string) *thrift.TypeDescriptor {
	var sb strings.Builder
	sb.WriteString("namespace go test\nstruct Req {\n")
	for i, f := range fields {
		fmt.Fprintf(&sb, "  %d: optional i32 %s\n", i+1, f)
	}
	sb.WriteString("}\nservice S { Req Foo(1: Req req) }\n")
	svc, err := thrift.NewDescritorFromContent(context.Background(), "a.thrift", sb.String(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	fn, err := svc.LookupFunctionByMethod("Foo")
	if err != nil {
		t.Fatal(err)
	}
	return fn.Request().Struct().FieldById(1).Type()
}

func trieOOBGetTrie(t testing.TB, desc *thrift.TypeDescriptor) *caching.TrieTree {
	v := reflect.ValueOf(desc.Struct()).Elem().FieldByName("names").FieldByName("trie")
	if v.IsNil() {
		t.Fatal("field name map is not a trie")
	}
	tr := (*caching.TrieTree)(unsafe.Pointer(v.Pointer()))
	if len(tr.Positions) != 1 {
		t.Fatalf("unexpected positions %v", tr.Positions)
	}
	return tr
}

func trieOOBConvert(desc *thrift.TypeDescriptor, key string) ([]byte, error) {
	cv := NewBinaryConv(conv.Options{})
	return cv.Do(context.Background(), desc, []byte(fmt.Sprintf(`{"%s":123}`, key)))
}

// forgeNeighbor moves Index into a buffer one TrieNode larger and lets the
// caller fill the slot right after the end (the "adjacent heap object").
func forgeNeighbor(tr *caching.TrieTree, fill func(slot unsafe.Pointer)) {
	old := tr.Index
	l := len(old)
	words := make([]uintptr, (l+1)*4) // noscan: we may put garbage in it
	copy(words, unsafe.Slice((*uintptr)(unsafe.Pointer(&old[0])), l*4))
	fill(unsafe.Pointer(&words[l*4]))
	tr.Index = unsafe.Slice((*caching.TrieNode)(unsafe.Pointer(&words[0])), l)
	trieOOBKeep = append(trieOOBKeep, old, words)
}

// 1. Deterministic: neighbor's first word is a valid *[]Pair whose entry
// matches the unknown key -> native lookup returns a field it must not.
func TestTrieGetOOB_ForgedNeighbor(t *testing.T) {
	const key = "nnnnnnnnnnn" // 'n' == 'm'+1 -> j == len(Index)
	desc := trieOOBStruct(t, []string{"a", "m"})
	tr := trieOOBGetTrie(t, desc)
	t.Logf("position=%v len(Index)=%d ('%c'..'%c')", tr.Positions, len(tr.Index), '.', '.'+len(tr.Index)-1)

	fm := desc.Struct().FieldByKey("m")
	pairs := []caching.Pair{{Val: unsafe.Pointer(fm), Key: key}}
	trieOOBKeep = append(trieOOBKeep, &pairs)
	forgeNeighbor(tr, func(slot unsafe.Pointer) { *(**[]caching.Pair)(slot) = &pairs })

	if p := tr.Get(key); p != nil {
		t.Fatalf("Go TrieTree.Get(%q) should be nil", key)
	}
	out, err := trieOOBConvert(desc, key)
	if err != nil {
		t.Fatal(err)
	}
	// field 2 (m), i32 = 123 : 08 0002 0000007b
	if bytes.Contains(out, []byte{0x08, 0x00, 0x02, 0x00, 0x00, 0x00, 0x7b}) {
		t.Fatalf("native trie_get read past Index end: unknown key %q was written as field 'm', out=%x", key, out)
	}
}

// 2. Deterministic: neighbor's first word is garbage -> SIGSEGV.
func TestTrieGetOOB_GarbageNeighbor(t *testing.T) {
	if os.Getenv(trieOOBChildEnv) == "garbage" {
		desc := trieOOBStruct(t, []string{"a", "m"})
		tr := trieOOBGetTrie(t, desc)
		forgeNeighbor(tr, func(slot unsafe.Pointer) { *(*uintptr)(slot) = 0xdead0000beef })
		_, err := trieOOBConvert(desc, "nnnnnnnnnnn")
		fmt.Println("CHILD-OK", err)
		return
	}
	crashed, out := trieOOBRunChild(t, "TestTrieGetOOB_GarbageNeighbor", "garbage", nil)
	if crashed {
		t.Fatalf("child crashed:\n%s", trieOOBStackSummary(out))
	}
}

// 3. Realistic: let the Go allocator place Index next to live/freed objects of
// the same size class whose first word is garbage, then look up an unknown key.
// Whether the OOB slot is the neighbor object or zeroed tail padding depends on
// len(Index)*32 vs. size classes (and the Go 1.22+ malloc header for >512B).
// Opt-in (DGO_TRIE_OOB_SPRAY=1): it spawns 160 child processes.
type trieOOBCase struct {
	name   string
	fields []string
	key    string
}

var trieOOBCases = []trieOOBCase{
	{"lower_m_exact2048", []string{"a", "m"}, "nnnnnnnnnnn"},
	{"lower_e_exact1792", []string{"a", "e"}, "fffffffffff"},
	{"lower_u_exact2304", []string{"a", "u"}, "vvvvvvvvvvv"},
	{"upper_A_exact640", []string{"x0", "xA"}, "xBxxxxxxxxx"},
	{"digit_9_exact384", []string{"x0", "x9"}, "x:xxxxxxxxx"},
	{"ctrl_l_pad2016", []string{"a", "l"}, "mmmmmmmmmmm"},   // 63*32=2016 -> class 2048, tail is zero
	{"ctrl_m_key_o", []string{"a", "m"}, "ooooooooooo"},     // j == len+1 -> rejected
	{"ctrl_m_known_key", []string{"a", "m"}, "mmmmmmmmmmm"}, // in range
}

func TestTrieGetOOB_HeapSpray(t *testing.T) {
	if mode := os.Getenv(trieOOBChildEnv); mode != "" {
		if mode == "spray" {
			trieOOBSprayChild(t)
		}
		return
	}
	if os.Getenv(trieOOBSprayEnv) == "" {
		t.Skipf("heap-layout experiment (slow, ~3min under -race); set %s=1 to run", trieOOBSprayEnv)
	}
	runs := 20
	if testing.Short() {
		runs = 5
	}
	t.Logf("%s GOARCH=%s", runtime.Version(), runtime.GOARCH)
	for _, c := range trieOOBCases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			n := 0
			var last string
			for i := 0; i < runs; i++ {
				crashed, out := trieOOBRunChild(t, "TestTrieGetOOB_HeapSpray", "spray",
					[]string{"DGO_TRIE_FIELDS=" + strings.Join(c.fields, ","), "DGO_TRIE_KEY=" + c.key})
				if crashed {
					n++
					last = out
				}
			}
			t.Logf("crashed %d/%d", n, runs)
			if n > 0 {
				t.Errorf("crashed %d/%d, last:\n%s", n, runs, trieOOBStackSummary(last))
			}
		})
	}
}

func trieOOBSprayChild(t *testing.T) {
	fields := strings.Split(os.Getenv("DGO_TRIE_FIELDS"), ",")
	key := os.Getenv("DGO_TRIE_KEY")

	// learn len(Index) first
	l := len(trieOOBGetTrie(t, trieOOBStruct(t, fields)).Index)
	size := l * 32

	// pointerful object of exactly `size` bytes, first word is garbage
	typ := reflect.StructOf([]reflect.StructField{
		{Name: "G", Type: reflect.TypeOf(uintptr(0))},
		{Name: "P", Type: reflect.TypeOf(unsafe.Pointer(nil))},
		{Name: "Pad", Type: reflect.ArrayOf(size/8-2, reflect.TypeOf(uintptr(0)))},
	})
	const n = 8192
	spray := make([]unsafe.Pointer, n)
	for i := range spray {
		p := unsafe.Pointer(reflect.New(typ).Pointer())
		*(*uintptr)(p) = 0xdead0000beef + uintptr(i)<<4
		spray[i] = p
	}
	for i := 0; i < n; i += 2 {
		spray[i] = nil // free every other slot; freed memory keeps its garbage
	}
	runtime.GC()
	runtime.GC()

	desc := trieOOBStruct(t, fields)
	tr := trieOOBGetTrie(t, desc)
	_, err := trieOOBConvert(desc, key)
	fmt.Printf("CHILD-OK len(Index)=%d size=%d err=%v\n", len(tr.Index), size, err)
	runtime.KeepAlive(spray)
}

func trieOOBRunChild(t *testing.T, test, mode string, env []string) (bool, string) {
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1")
	cmd.Env = append(append(os.Environ(), trieOOBChildEnv+"="+mode), env...)
	out, err := cmd.CombinedOutput()
	s := string(out)
	return err != nil && !strings.Contains(s, "CHILD-OK"), s
}

func trieOOBStackSummary(out string) string {
	var keep []string
	for _, ln := range strings.Split(out, "\n") {
		if strings.Contains(ln, "signal") || strings.Contains(ln, "fault") ||
			strings.Contains(ln, "j2t") || strings.Contains(ln, "panic") ||
			strings.Contains(ln, "unexpected return pc") {
			keep = append(keep, ln)
		}
		if len(keep) >= 12 {
			break
		}
	}
	return strings.Join(keep, "\n")
}
