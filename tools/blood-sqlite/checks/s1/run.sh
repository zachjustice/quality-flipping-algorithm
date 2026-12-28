#!/usr/bin/env bash
set -euo pipefail
unset LD_LIBRARY_PATH DYLD_LIBRARY_PATH DYLD_FALLBACK_LIBRARY_PATH
ulimit -c 0
./smoke
if [[ $(uname -s) == Darwin ]]; then
    lib=libsmoke.dylib
    missing='Library not loaded: @rpath/libsmoke.dylib'
    nm -gU "$lib" | awk '{sub(/^_/, "", $NF); print $NF}' > exports
    otool -L probe "$lib"
    otool -L probe | grep -F '@rpath/libsmoke.dylib'
else
    lib=libsmoke.so
    missing='libsmoke.so: cannot open shared object file'
    nm -D --defined-only "$lib" | awk '{print $NF}' > exports
    readelf -d probe "$lib" | grep -E 'NEEDED|RUNPATH|RPATH'
    readelf -d probe | grep -F '[$ORIGIN]'
    readelf -n probe "$lib"
    objdump -T probe "$lib" | grep -oE 'GLIBC_[0-9.]+' | sort -Vu
fi
LC_ALL=C sort exports > actual
diff -u - actual <<'SYMBOLS'
blood_cdylib_last_trap
blood_last_trap_code
blood_last_trap_msg
blood_thread_enter
blood_thread_leave
qfa_echo
qfa_roundtrip
qfa_slice
SYMBOLS

# Relocate both artifacts away from the build path and run from another cwd.
mkdir bundle
mv probe "$lib" bundle/
bundle/probe
mv "bundle/$lib" hidden
if bundle/probe > missing.log 2>&1; then
    echo "unexpected success without $lib" >&2
    exit 1
fi
grep -F "$missing" missing.log
mv hidden "bundle/$lib"
