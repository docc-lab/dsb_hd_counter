#!/bin/bash
# Build wrk2 from the tree's copy (dsb_hd_counter/wrk2: Makefile, src/, deps/ with LuaJIT) on a node and install it where the
# drivers expect it (Dec 1 2026, the 5.2 port). Run on node-0; the build happens on the generator node (wrk2 runs there).
#   usage: build-wrk2.sh [NODE] [SRC_DIR] [DEST]      defaults: node-1, /local/hr/wrk2, /tmp/wrk
# The tree is rsynced to the node, built with make (needs gcc, make, libssl-dev, zlib1g-dev; apt-get is tried when missing),
# the binary copied to DEST, and `wrk --version`-style sanity (the usage line) is printed. Exit 1 when no binary results.
# The tree's wrk2/deps/luajit is a git submodule (empty in the checkout): the node clones LuaJIT v2.1 into it when the Makefile is absent.
# lua-socket: the submission's lua scripts do require("socket") (socket.gettime for the seed); wrk2's bundled LuaJIT finds the Debian package's module.
set -u
NODE=${1:-node-1}; SRC=${2:-/local/hr/wrk2}; DEST=${3:-/tmp/wrk}
[ -f $SRC/Makefile ] && [ -d $SRC/src ] || { echo "no wrk2 source at $SRC (Makefile + src/); push the tree first"; exit 1; }
rsync -a --delete $SRC/ $NODE:/tmp/wrk2-src/ || { echo "rsync to $NODE failed"; exit 1; }
ssh -n -o BatchMode=yes $NODE 'set -e; cd /tmp/wrk2-src
  for p in gcc make libssl-dev zlib1g-dev lua-socket; do dpkg -s $p > /dev/null 2>&1 || need="$need $p"; done
  [ -z "${need:-}" ] || { echo "installing:$need"; sudo apt-get install -y -q $need > /tmp/wrk2-apt.log 2>&1 || { echo "apt-get failed (see /tmp/wrk2-apt.log)"; exit 1; }; }
  [ -f deps/luajit/Makefile ] || { echo "LuaJIT submodule absent: cloning v2.1"; rm -rf deps/luajit; git clone -q --depth 1 --branch v2.1 https://github.com/LuaJIT/LuaJIT.git deps/luajit > /tmp/wrk2-luajit.log 2>&1 || { echo "LuaJIT clone failed (see /tmp/wrk2-luajit.log)"; exit 1; }; }
  make -j4 > /tmp/wrk2-build.log 2>&1 || { tail -20 /tmp/wrk2-build.log; exit 1; }
  cp wrk '"$DEST"'; chmod +x '"$DEST"'
  echo "built: $(ls -la '"$DEST"' | cut -c1-80)"; '"$DEST"' 2>&1 | head -2' || { echo "wrk2 build FAILED on $NODE"; exit 1; }
echo "wrk2 at $NODE:$DEST"
