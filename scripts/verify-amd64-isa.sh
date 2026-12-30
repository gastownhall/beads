#!/usr/bin/env bash
#
# verify-amd64-isa.sh - Fail unless a linux/amd64 bd binary runs on a baseline
# x86-64 (x86-64-v1) CPU.
# Usage: ./scripts/verify-amd64-isa.sh <path-to-binary>
#
# #8779: the 1.4.0 linux_amd64 release was built on the Ubuntu 26.04 GitHub
# runner, which installs Ubuntu's amd64v3 package variant
# (actions/runner-images#15409). That gcc is configured
# --with-arch-64=x86-64-v3, so the cgo C code (SQLite, zstd, runtime/cgo) was
# compiled with AVX2, BMI2 and FMA, and the variant's crt1.o carries a
# GNU_PROPERTY_X86_ISA_1_NEEDED note that makes glibc >= 2.33 refuse to start
# the binary on older CPUs ("CPU ISA level is lower than required").
# GOAMD64=v1 covered neither: it only governs the Go compiler.
#
# Three checks, all required:
#  1. Go code: the build info records GOAMD64=v1.
#  2. Link: the ELF ISA note (what ld.so enforces) names no level above
#     x86-64-baseline. An absent note is no requirement.
#  3. C code: no VEX- or EVEX-encoded instruction (AVX, AVX2, FMA, F16C,
#     AVX-512) in the C-compiled functions. gcc writes no ISA note for -march
#     by default, so a v3 compiler with a baseline crt1.o passes check 2. The
#     C functions are found through their .eh_frame FDEs: Go functions have
#     none, so Go's own runtime-dispatched AVX2/AVX-512 paths are not scanned.
#     BMI1/BMI2/LZCNT are not checked: zstd dispatches its BMI2 paths on cpuid.
#
# Like verify-android-elf.sh, a missing readelf/objdump/strings is an error,
# not a skip: a skip would report an unchecked binary as verified.

set -euo pipefail

readonly max_isa_level="x86-64-baseline"
# A cgo bd has ~500k C instructions (SQLite, zstd, runtime/cgo). Far fewer
# means the FDE scan did not find the C code, and a pass would be vacuous.
readonly min_c_instructions=10000

if [[ $# -ne 1 ]]; then
    echo "Usage: $0 <path-to-binary>" >&2
    exit 2
fi

binary_path="$1"

for tool in readelf objdump strings; do
    if ! command -v "$tool" >/dev/null 2>&1; then
        echo "ERROR: '$tool' is required to verify the x86-64 ISA level of $binary_path" >&2
        exit 1
    fi
done

if [[ ! -f "$binary_path" ]]; then
    echo "ERROR: binary not found: $binary_path" >&2
    exit 1
fi

status=0
header="$(readelf -hW "$binary_path")" || status=$?
if ((status != 0)); then
    echo "ERROR: readelf -hW could not read $binary_path (exit $status)" >&2
    exit 1
fi
if ! grep -qE '^[[:space:]]*Machine:[[:space:]]+Advanced Micro Devices X86-64[[:space:]]*$' <<<"$header"; then
    echo "ERROR: $binary_path is not an x86-64 ELF; this check is for the linux/amd64 build only" >&2
    exit 1
fi

# 1. Go code level.
# No early awk exit: under pipefail a SIGPIPE'd strings would fail the script.
goamd64="$(strings "$binary_path" | awk '!found && $1 == "build" && $2 ~ /^GOAMD64=/ { sub(/^GOAMD64=/, "", $2); print $2; found = 1 }')"
if [[ "$goamd64" != "v1" ]]; then
    echo "ERROR: $binary_path was built with GOAMD64=${goamd64:-<unrecorded>}, want v1 (#8779)" >&2
    exit 1
fi

# 2. ELF ISA note. readelf prints the property on the "Properties:" line or on
# a continuation line, so match it anywhere. Unknown tokens (old binutils bit
# names) fail closed.
status=0
notes="$(readelf -nW "$binary_path")" || status=$?
if ((status != 0)); then
    echo "ERROR: readelf -nW could not read $binary_path (exit $status)" >&2
    exit 1
fi
isa_needed="none"
too_high=""
while IFS= read -r needed; do
    [[ -n "$needed" ]] || continue
    isa_needed="$needed"
    IFS=',' read -ra levels <<<"$needed"
    for level in "${levels[@]}"; do
        level="${level#"${level%%[![:space:]]*}"}"
        level="${level%"${level##*[![:space:]]}"}"
        # readelf lists levels in ascending order, so the last one is the highest.
        if [[ "$level" != "$max_isa_level" && "$level" != "<None>" ]]; then
            too_high="$level"
        fi
    done
done < <(grep -oE 'x86 ISA needed: .*' <<<"$notes" | sed -E 's/^x86 ISA needed: //; s/[[:space:]]+$//')
if [[ -n "$too_high" ]]; then
    echo "ERROR: $binary_path has an ELF note 'x86 ISA needed: $isa_needed'; glibc refuses to start it on CPUs below $too_high (want at most $max_isa_level, #8779)" >&2
    echo "An object linked in was marked $too_high: usually crt1.o from an amd64v3 libc6-dev (Ubuntu 26.04 runner image, actions/runner-images#15409). Build on a baseline image (ubuntu-24.04)." >&2
    exit 1
fi

# 3. C code. FDE lines carry "pc=<start>..<end>"; merge them into a few ranges.
status=0
frames="$(readelf --debug-dump=frames "$binary_path" 2>/dev/null)" || status=$?
if ((status != 0)); then
    echo "ERROR: readelf --debug-dump=frames could not read $binary_path (exit $status)" >&2
    exit 1
fi
ranges=()
cur_start=-1
cur_end=-1
while read -r start end; do
    if ((cur_start >= 0 && start <= cur_end + 64)); then
        ((end > cur_end)) && cur_end=$end
        continue
    fi
    ((cur_start >= 0)) && ranges+=("$cur_start $cur_end")
    cur_start=$start
    cur_end=$end
done < <(grep -oE 'pc=[0-9a-f]+\.\.[0-9a-f]+' <<<"$frames" |
    sed -E 's/^pc=([0-9a-f]+)\.\.([0-9a-f]+)$/\1 \2/' |
    while read -r s e; do echo "$((16#$s)) $((16#$e))"; done | sort -n -k1,1)
((cur_start >= 0)) && ranges+=("$cur_start $cur_end")

scan="$(
    # ${a[@]+...}: bash 3.2 (macOS) treats an empty array as unbound under set -u.
    for range in ${ranges[@]+"${ranges[@]}"}; do
        objdump -d -M intel --no-show-raw-insn \
            --start-address="$(printf '0x%x' "${range% *}")" \
            --stop-address="$(printf '0x%x' "${range#* }")" "$binary_path"
    done | awk '
        /^ *[0-9a-f]+:\t/ {
            split($0, f, "\t"); ins = f[2]; sub(/^ +/, "", ins)
            n = split(ins, w, " "); i = 1
            # Prefixes, and the {vex}/{vex3}/{evex} pseudo-prefixes objdump
            # prints before an encoding-ambiguous mnemonic.
            while (i < n && w[i] ~ /^(rep|repz|repnz|repe|repne|lock|notrack|bnd|data16|addr32|cs|ds|es|fs|gs|ss|[{](vex|vex3|evex)[}])$/) i++
            mn = w[i]; total++
            vex = (mn ~ /^v/ && mn !~ /^(verr|verw|vmcall|vmlaunch|vmresume|vmxoff|vmxon|vmread|vmwrite|vmptrld|vmptrst|vmclear|vmfunc|vmrun|vmload|vmsave|vmmcall)$/)
            evex = (ins ~ /zmm/ || mn ~ /^k(mov|and|andn|or|xor|xnor|not|ortest|test|shiftl|shiftr|add|unpck)[bwdq]/)
            if (vex || evex) { bad++; if (bad <= 5) sample = sample "\n    " f[1] " " ins }
        }
        END { printf "%d %d%s\n", total, bad, sample }'
)"
read -r c_instructions c_vex <<<"${scan%%$'\n'*}"
if ((c_instructions < min_c_instructions)); then
    echo "ERROR: found only $c_instructions instructions in the C code of $binary_path (want >= $min_c_instructions); the .eh_frame scan did not find the cgo code, so the AVX check would be vacuous" >&2
    exit 1
fi
if ((c_vex > 0)); then
    echo "ERROR: $binary_path has $c_vex AVX/AVX2/FMA/AVX-512 instructions in its C code (want 0 for $max_isa_level, #8779); first ones:" >&2
    echo "${scan#*$'\n'}" >&2
    echo "The C compiler targeted above x86-64: a -march in CGO_CFLAGS, or a gcc configured --with-arch-64=x86-64-v3 (Ubuntu's amd64v3 variant, actions/runner-images#15409)." >&2
    exit 1
fi

echo "OK: $binary_path runs on $max_isa_level x86-64 (GOAMD64=v1, ISA note: $isa_needed, $c_instructions C instructions with no AVX/AVX-512)"
