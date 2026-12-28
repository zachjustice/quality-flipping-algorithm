#!/usr/bin/env bash
# Run in a fresh scratch directory populated by S1.sh.
set -euo pipefail
mkdir tool driver
tar -xzf blood-*.tar.gz -C tool
tar -xzf driver.tar.gz --strip-components=1 -C driver
echo 'Workspace { members: ["driver", "spike"] }' > workspace.blood
export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
compiler=(tool/blood)
ext=dylib
if [[ $(uname -s) == Linux ]]; then
    ext=so
    export PATH=/usr/lib/llvm-16/bin:$PATH
    clang --version
    if [[ -f qemu-x86_64-static ]]; then
        compiler=(./qemu-x86_64-static -cpu max tool/blood)
    fi
fi
"${compiler[@]}" build spike --release --cdylib --emit-header smoke.h -o "$PWD/libsmoke.$ext"
