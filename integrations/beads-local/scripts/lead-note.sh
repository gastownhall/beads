#!/usr/bin/env bash
# lead-note.sh A<n> "text": record a lead decision in the action register, on the action's tracker issue, and redraw the page.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"
exec python "$S/lead_note.py" "$@"
