#!/usr/bin/env sh
# Show or clear the static maintenance screen: ./maintenance.sh on|off|status
set -eu
cd "$(dirname "$0")"
case "${1:-status}" in
  on) touch maintenance/enabled; echo "Maintenance screen enabled." ;;
  off) rm -f maintenance/enabled; echo "Maintenance screen disabled." ;;
  status) if [ -f maintenance/enabled ]; then echo enabled; else echo disabled; fi ;;
  *) echo "Usage: $0 on|off|status" >&2; exit 2 ;;
esac
