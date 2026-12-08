#!/bin/sh
#===============================================================================
# Script:       postinstall.sh
# Purpose:      Package post-install step (deb postinst, rpm %post): give the two
#               installed programs the cap_net_bind_service file capability so a
#               normal user can serve the shipped profiles on Modbus port 502.
#               Runs on every install and upgrade, because replacing a file
#               drops its capabilities. Never fails the installation.
# Developer:    Alex Chapelle <alex@vaiolabs.com>
# Version:      0.0.1
# Last edit:    2026-12-08
#===============================================================================

# dpkg and rpm run this with /bin/sh (dash on Debian/Ubuntu), so it is POSIX sh:
# errexit only, as pipefail and errtrace do not exist there.
set -o errexit

NULL="/dev/null"
CAPABILITY="cap_net_bind_service=+ep"
PROGRAMS="/usr/bin/modbus-tcp-simulator /usr/bin/modbus-tcp-mockserver"

main() {
    if ! set_bind_capability; then
        printf '%s\n' "modbus-tcp-simulator: could not set ${CAPABILITY%%=*} on the programs; without root, profiles on ports below 1024 (such as 502) fall back to port 50234."
    fi
    exit 0
}

set_bind_capability() {
    if ! command -v setcap 1>"${NULL}" 2>&1; then
        return 1
    fi

    for program in ${PROGRAMS}; do
        if ! setcap "${CAPABILITY}" "${program}" 1>"${NULL}" 2>&1; then
            return 1
        fi
    done

    return 0
}

main "$@"
