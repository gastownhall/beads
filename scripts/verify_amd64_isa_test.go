package scripts_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// verifyAmd64ISAHeader is `readelf -hW` of the 1.4.0 linux_amd64 release,
// trimmed to the line verify-amd64-isa.sh reads.
const verifyAmd64ISAHeader = `ELF Header:
  Class:                             ELF64
  Machine:                           Advanced Micro Devices X86-64
  Version:                           0x1
`

// verifyAmd64ISANote returns `readelf -nW` output whose property note carries
// the given "x86 ISA needed" list, as the 1.3.4 (baseline) and 1.4.0 (v3)
// releases print it.
func verifyAmd64ISANote(needed string) string {
	return `
Displaying notes found in: .note.gnu.build-id
  Owner                Data size 	Description
  GNU                  0x00000014	NT_GNU_BUILD_ID (unique build ID bitstring)
    Build ID: 4432566704ed03e0f1fc9364a20f4adff97e7d51

Displaying notes found in: .note.gnu.property
  Owner                Data size 	Description
  GNU                  0x00000010	NT_GNU_PROPERTY_TYPE_0
      Properties: x86 ISA needed: ` + needed + `

Displaying notes found in: .note.ABI-tag
  Owner                Data size 	Description
  GNU                  0x00000010	NT_GNU_ABI_TAG (ABI version tag)
    OS: Linux, ABI: 3.2.0
`
}

// verifyAmd64ISAStrings is the build-info part of `strings` on a bd binary.
func verifyAmd64ISAStrings(goamd64Line string) string {
	return "go1.27.4\npath\tgithub.com/steveyegge/beads/cmd/bd\nbuild\t-tags=gms_pure_go\nbuild\tCGO_ENABLED=1\nbuild\tGOARCH=amd64\n" + goamd64Line + "\nbuild\tGOOS=linux\n"
}

// verifyAmd64ISAFrames returns `readelf --debug-dump=frames` with one FDE
// per [start, end) range.
func verifyAmd64ISAFrames(ranges ...[2]uint64) string {
	var b strings.Builder
	b.WriteString("Contents of the .eh_frame section:\n\n\n00000000 0000000000000014 00000000 CIE\n  Version:               1\n  Augmentation:          \"zR\"\n\n")
	for i, r := range ranges {
		fmt.Fprintf(&b, "%08x 0000000000000010 %08x FDE cie=00000000 pc=%016x..%016x\n  DW_CFA_nop\n\n", 0x18+i*0x14, 0x1c+i*0x14, r[0], r[1])
	}
	return b.String()
}

// verifyAmd64ISABaseline are baseline x86-64 instructions as objdump -M intel
// prints them, including the cases the scan must not count: BMI (zstd
// dispatches it on cpuid), tzcnt (runs as bsf before BMI1), prefixes, and the
// v-named non-VEX instructions.
var verifyAmd64ISABaseline = []string{
	"mov    rax,QWORD PTR [rbp-0x8]",
	"rep stos QWORD PTR es:[rdi],rax",
	"tzcnt  edx,edx",
	"shlx   rax,r14,rbx",
	"lock cmpxchg QWORD PTR [rdi],rsi",
	"movdqa xmm0,XMMWORD PTR [rip+0x10]        # 4c08c68 <preUpdateHookTrampoline@@Base+0xd54868>",
	"pxor   xmm1,xmm1",
	"notrack jmp rax",
	"verw   ax",
	"call   403210 <__assert_fail@plt>",
	"(bad)",
	".byte 0x8d",
}

// verifyAmd64ISADisasm returns objdump output for one range: n instructions,
// the last len(extra) of them replaced by extra.
func verifyAmd64ISADisasm(n int, extra ...string) string {
	var b strings.Builder
	b.WriteString("\nbd:     file format elf64-x86-64\n\n\nDisassembly of section .text:\n\n0000000000403000 <_cgo_topofstack@@Base-0x9a7e0>:\n")
	for i := 0; i < n; i++ {
		ins := verifyAmd64ISABaseline[i%len(verifyAmd64ISABaseline)]
		if j := i - (n - len(extra)); j >= 0 {
			ins = extra[j]
		}
		fmt.Fprintf(&b, "  %x:\t%s\n", 0x403000+4*i, ins)
	}
	return b.String()
}

type verifyAmd64ISAFixture struct {
	header, notes, frames, disasm, strings string
	// missing names fake tools left off PATH; failReadelf makes readelf exit
	// 1 for the argument it names.
	missing     []string
	failReadelf string
	args        []string
	missingFile bool
}

func baseVerifyAmd64ISAFixture() verifyAmd64ISAFixture {
	return verifyAmd64ISAFixture{
		header:  verifyAmd64ISAHeader,
		notes:   verifyAmd64ISANote("x86-64-baseline"),
		frames:  verifyAmd64ISAFrames([2]uint64{0x403000, 0x40d000}),
		disasm:  verifyAmd64ISADisasm(12000),
		strings: verifyAmd64ISAStrings("build\tGOAMD64=v1"),
	}
}

// TestVerifyAmd64ISA pins the bd-linux-amd64 release post hook (#8779): the
// 1.4.0 binary, built on the Ubuntu 26.04 runner's amd64v3 toolchain, carried
// an x86-64-v3 ISA note (glibc refuses to start it on older CPUs) and AVX2/FMA
// in its cgo C code, while GOAMD64 was still v1. Each check must fail on its
// own, a vacuous C scan must fail, and a missing tool must fail rather than
// skip: a skip reports an unchecked binary as verified.
func TestVerifyAmd64ISA(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook runs on the Linux release runner only")
	}
	tests := []struct {
		name       string
		edit       func(*verifyAmd64ISAFixture)
		wantExit   int
		wantOutput string
	}{
		{
			name:       "baseline binary (1.3.4 shape)",
			wantOutput: "OK: ${BIN} runs on x86-64-baseline x86-64 (GOAMD64=v1, ISA note: x86-64-baseline, 12000 C instructions with no AVX/AVX-512)",
		},
		{
			name: "no ISA note is no requirement",
			edit: func(f *verifyAmd64ISAFixture) {
				f.notes = "\nDisplaying notes found in: .note.ABI-tag\n    OS: Linux, ABI: 3.2.0\n"
			},
			wantOutput: "ISA note: none, 12000 C instructions",
		},
		{
			name: "ISA note on a continuation line",
			edit: func(f *verifyAmd64ISAFixture) {
				f.notes = "  GNU                  0x00000020\tNT_GNU_PROPERTY_TYPE_0\n      Properties: x86 feature used: x86, x87\n\tx86 ISA needed: x86-64-baseline, x86-64-v3\n"
			},
			wantExit:   1,
			wantOutput: "glibc refuses to start it on CPUs below x86-64-v3",
		},
		{
			name:       "x86-64-v3 ISA note (1.4.0 shape)",
			edit:       func(f *verifyAmd64ISAFixture) { f.notes = verifyAmd64ISANote("x86-64-baseline, x86-64-v2, x86-64-v3") },
			wantExit:   1,
			wantOutput: "has an ELF note 'x86 ISA needed: x86-64-baseline, x86-64-v2, x86-64-v3'; glibc refuses to start it on CPUs below x86-64-v3 (want at most x86-64-baseline, #8779)",
		},
		{
			name:       "x86-64-v2 ISA note",
			edit:       func(f *verifyAmd64ISAFixture) { f.notes = verifyAmd64ISANote("x86-64-baseline, x86-64-v2") },
			wantExit:   1,
			wantOutput: "CPUs below x86-64-v2",
		},
		{
			name:       "unknown ISA token fails closed",
			edit:       func(f *verifyAmd64ISAFixture) { f.notes = verifyAmd64ISANote("<unknown: 40>") },
			wantExit:   1,
			wantOutput: "CPUs below <unknown: 40>",
		},
		{
			name:       "GOAMD64=v3",
			edit:       func(f *verifyAmd64ISAFixture) { f.strings = verifyAmd64ISAStrings("build\tGOAMD64=v3") },
			wantExit:   1,
			wantOutput: "was built with GOAMD64=v3, want v1 (#8779)",
		},
		{
			name:       "GOAMD64 unrecorded",
			edit:       func(f *verifyAmd64ISAFixture) { f.strings = verifyAmd64ISAStrings("build\tGOEXPERIMENT=") },
			wantExit:   1,
			wantOutput: "was built with GOAMD64=<unrecorded>, want v1",
		},
		{
			name:       "first GOAMD64 build line wins",
			edit:       func(f *verifyAmd64ISAFixture) { f.strings += "build GOAMD64=v3\n" },
			wantOutput: "OK: ",
		},
		{
			name: "AVX2 in C code (baseline note, v3 compiler)",
			edit: func(f *verifyAmd64ISAFixture) {
				f.disasm = verifyAmd64ISADisasm(12000, "vzeroupper", "vpaddd ymm0,ymm1,ymm2")
			},
			wantExit:   1,
			wantOutput: "has 2 AVX/AVX2/FMA/AVX-512 instructions in its C code (want 0 for x86-64-baseline, #8779)",
		},
		{
			name:       "FMA in C code",
			edit:       func(f *verifyAmd64ISAFixture) { f.disasm = verifyAmd64ISADisasm(12000, "vfmadd132sd xmm1,xmm2,xmm4") },
			wantExit:   1,
			wantOutput: "vfmadd132sd xmm1,xmm2,xmm4",
		},
		{
			name:       "F16C in C code",
			edit:       func(f *verifyAmd64ISAFixture) { f.disasm = verifyAmd64ISADisasm(12000, "vcvtph2ps xmm0,xmm1") },
			wantExit:   1,
			wantOutput: "has 1 AVX/AVX2/FMA/AVX-512",
		},
		{
			name: "AVX-512 in C code",
			edit: func(f *verifyAmd64ISAFixture) {
				f.disasm = verifyAmd64ISADisasm(12000, "kmovw  k1,eax", "vmovdqu64 zmm0,ZMMWORD PTR [rsi]", "{evex} vpdpbusd xmm0,xmm1,xmm2")
			},
			wantExit:   1,
			wantOutput: "has 3 AVX/AVX2/FMA/AVX-512",
		},
		{
			name:       "exactly the minimum C instructions",
			edit:       func(f *verifyAmd64ISAFixture) { f.disasm = verifyAmd64ISADisasm(10000) },
			wantOutput: "10000 C instructions with no AVX/AVX-512",
		},
		{
			name:       "too few C instructions",
			edit:       func(f *verifyAmd64ISAFixture) { f.disasm = verifyAmd64ISADisasm(9999) },
			wantExit:   1,
			wantOutput: "found only 9999 instructions in the C code",
		},
		{
			name:       "no FDEs",
			edit:       func(f *verifyAmd64ISAFixture) { f.frames = verifyAmd64ISAFrames() },
			wantExit:   1,
			wantOutput: "found only 0 instructions in the C code",
		},
		{
			name: "not an x86-64 ELF",
			edit: func(f *verifyAmd64ISAFixture) {
				f.header = strings.Replace(verifyAmd64ISAHeader, "Advanced Micro Devices X86-64", "AArch64", 1)
			},
			wantExit:   1,
			wantOutput: "is not an x86-64 ELF",
		},
		{
			name:       "readelf -nW fails",
			edit:       func(f *verifyAmd64ISAFixture) { f.failReadelf = "-nW" },
			wantExit:   1,
			wantOutput: "readelf -nW could not read",
		},
		{
			name:       "readelf frames dump fails",
			edit:       func(f *verifyAmd64ISAFixture) { f.failReadelf = "--debug-dump=frames" },
			wantExit:   1,
			wantOutput: "readelf --debug-dump=frames could not read",
		},
		{name: "readelf not on PATH", edit: func(f *verifyAmd64ISAFixture) { f.missing = []string{"readelf"} }, wantExit: 1, wantOutput: "'readelf' is required"},
		{name: "objdump not on PATH", edit: func(f *verifyAmd64ISAFixture) { f.missing = []string{"objdump"} }, wantExit: 1, wantOutput: "'objdump' is required"},
		{name: "strings not on PATH", edit: func(f *verifyAmd64ISAFixture) { f.missing = []string{"strings"} }, wantExit: 1, wantOutput: "'strings' is required"},
		{name: "binary missing", edit: func(f *verifyAmd64ISAFixture) { f.missingFile = true }, wantExit: 1, wantOutput: "binary not found"},
		{name: "no argument", edit: func(f *verifyAmd64ISAFixture) { f.args = []string{} }, wantExit: 2, wantOutput: "Usage:"},
		{name: "two arguments", edit: func(f *verifyAmd64ISAFixture) { f.args = []string{"a", "b"} }, wantExit: 2, wantOutput: "Usage:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := baseVerifyAmd64ISAFixture()
			if test.edit != nil {
				test.edit(&fixture)
			}
			run := runVerifyAmd64ISA(t, fixture)
			if got := exitCode(run.err); got != test.wantExit {
				t.Fatalf("exit = %d, want %d; error=%v\n%s", got, test.wantExit, run.err, run.output)
			}
			if want := strings.ReplaceAll(test.wantOutput, "${BIN}", run.binary); !strings.Contains(run.output, want) {
				t.Fatalf("output does not contain %q:\n%s", want, run.output)
			}
			if test.wantExit == 0 {
				wantReadelf := []string{"-hW " + run.binary, "-nW " + run.binary, "--debug-dump=frames " + run.binary}
				if strings.Join(run.readelfCalls, "\n") != strings.Join(wantReadelf, "\n") {
					t.Fatalf("readelf calls = %q, want %q", run.readelfCalls, wantReadelf)
				}
			}
		})
	}
}

// TestVerifyAmd64ISAMergesFDERanges pins how the C scan finds the cgo code:
// FDEs sorted by start, merged across gaps of at most 64 bytes (alignment
// padding between C functions), one objdump per merged range, and every
// range's instructions counted.
func TestVerifyAmd64ISAMergesFDERanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook runs on the Linux release runner only")
	}
	fixture := baseVerifyAmd64ISAFixture()
	fixture.frames = verifyAmd64ISAFrames(
		[2]uint64{0x403300, 0x403310}, // more than 64 bytes past the last: new range
		[2]uint64{0x403120, 0x403200}, // 0x20 past the first: merged
		[2]uint64{0x403000, 0x403100},
		[2]uint64{0x403240, 0x403250}, // exactly 64 bytes past: merged
		[2]uint64{0x403130, 0x403140}, // inside a merged range
	)
	fixture.disasm = verifyAmd64ISADisasm(6000)
	run := runVerifyAmd64ISA(t, fixture)
	if err := run.err; err != nil {
		t.Fatalf("exit = %d, want 0: %v\n%s", exitCode(err), err, run.output)
	}
	if want := "12000 C instructions with no AVX/AVX-512"; !strings.Contains(run.output, want) {
		t.Fatalf("output does not contain %q (both ranges counted):\n%s", want, run.output)
	}
	want := []string{
		"-d -M intel --no-show-raw-insn --start-address=0x403000 --stop-address=0x403250 " + run.binary,
		"-d -M intel --no-show-raw-insn --start-address=0x403300 --stop-address=0x403310 " + run.binary,
	}
	if strings.Join(run.objdumpCalls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("objdump calls = %q, want %q", run.objdumpCalls, want)
	}
}

type verifyAmd64ISARun struct {
	output       string
	binary       string
	readelfCalls []string
	objdumpCalls []string
	err          error
}

// runVerifyAmd64ISA runs the script with PATH holding only fake readelf,
// objdump and strings plus the host text tools the script pipes through, so
// the host's binutils can neither satisfy nor mask a check.
func runVerifyAmd64ISA(t *testing.T, f verifyAmd64ISAFixture) verifyAmd64ISARun {
	t.Helper()

	bash := requireHostTool(t, "bash")
	cat := requireHostTool(t, "cat")
	bin := t.TempDir()
	state := t.TempDir()
	for _, tool := range []string{"grep", "sed", "awk", "sort"} {
		if err := os.Symlink(requireHostTool(t, tool), filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"header": f.header, "notes": f.notes, "frames": f.frames, "disasm": f.disasm, "strings": f.strings,
		"readelf-calls": "", "objdump-calls": "",
	} {
		if err := os.WriteFile(filepath.Join(state, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(state, "bd")
	if !f.missingFile {
		if err := os.WriteFile(binary, []byte("not really an ELF"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fakes := map[string]string{
		"readelf": fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >>%[1]q/readelf-calls
if [ "$1" = %[3]q ]; then exit 1; fi
case "$1" in
-hW) exec %[2]q %[1]q/header ;;
-nW) exec %[2]q %[1]q/notes ;;
--debug-dump=frames) exec %[2]q %[1]q/frames ;;
esac
echo "fake readelf: unexpected arguments: $*" >&2
exit 64
`, state, cat, f.failReadelf),
		"objdump": fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >>%[1]q/objdump-calls
exec %[2]q %[1]q/disasm
`, state, cat),
		"strings": fmt.Sprintf("#!/bin/sh\nexec %[2]q %[1]q/strings\n", state, cat),
	}
	for name, body := range fakes {
		if !slices.Contains(f.missing, name) {
			writeExecutable(t, filepath.Join(bin, name), body)
		}
	}

	args := f.args
	if args == nil {
		args = []string{binary}
	}
	cmdArgs := append([]string{"--noprofile", "--norc", "-c",
		`PATH="$BEADS_TEST_COMMAND_PATH"; export PATH; exec "$BASH" --noprofile --norc "$@"`,
		"script-test", "scripts/verify-amd64-isa.sh"}, args...)
	cmd := exec.Command(bash, cmdArgs...)
	cmd.Dir = sourceRepoRoot(t)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"BEADS_TEST_COMMAND_PATH=" + bin,
		"LC_ALL=C",
		"LANG=C",
		"BASH_ENV=",
		"ENV=",
	}
	output, err := cmd.CombinedOutput()
	return verifyAmd64ISARun{
		output:       string(output),
		binary:       binary,
		readelfCalls: readCallLines(t, filepath.Join(state, "readelf-calls")),
		objdumpCalls: readCallLines(t, filepath.Join(state, "objdump-calls")),
		err:          err,
	}
}
