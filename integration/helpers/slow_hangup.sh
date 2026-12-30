#!/bin/sh
# A session command that still needs a moment after its terminal hangs up, as
# an editor or an agent does while it saves.
trap 'sleep 0.3; kill "$!" 2>/dev/null; exit 0' HUP
sleep 600 &
echo ready
wait
