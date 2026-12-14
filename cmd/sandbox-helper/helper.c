/* Copyright (c) Contributors to the Apptainer project, established as
 *   Apptainer a Series of LF Projects LLC.
 *   For website terms of use, trademark policy, privacy policy and other
 *   project policies see https://lfprojects.org/policies
 * Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
 * This software is licensed under a 3-clause BSD license. Please consult the
 * LICENSE.md file distributed with the sources of this project regarding your
 * rights to use or distribute this software.
 */

#define _GNU_SOURCE

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>

/*
 * apptainer-sandbox-helper
 *
 * A minimal privilege-drop helper for the sandbox (microVM) engine. It runs as
 * the microVM's root (uid 0) and performs the same sequence of syscalls the
 * container engine's starter uses (cmd/starter/c/starter.c:317-343) and the
 * microsandbox agentd uses (crates/agentd/lib/session.rs):
 *
 *   1. chroot(rootfs)        -- enter the target root
 *   2. chdir(workdir)        -- set the working directory (fall back to "/")
 *   3. setgroups(0, NULL)    -- clear supplementary groups
 *   4. setgid(gid)           -- set primary group
 *   5. setuid(uid)           -- set real/effective/saved uid
 *   6. execvp(command, ...)  -- exec the target (inherited environment)
 *
 * Usage:
 *   helper <rootfs> <uid> <gid> <workdir> <command> [args...]
 *
 * The environment is inherited from the invoking shell (the engine script
 * exports HOME/USER/LOGNAME/PS1/APPTAINER_* before exec'ing the helper) and
 * is preserved through the setuid and the final exec. There is no PAM, no su,
 * and no shell interpretation -- the SIF image is not required to ship any of
 * these, only the command itself (and its shebang interpreter, if it is a
 * script).
 *
 * The helper is a static musl binary, bind-mounted into the microVM as /helper.
 */

static void fail(const char *what) {
    perror(what);
    exit(73); /* EX_CANTCREAT / EX_OSERR-ish; a hard setup failure */
}

int main(int argc, char **argv) {
    /* Minimum: rootfs, uid, gid, workdir, command. */
    if (argc < 6) {
        fprintf(stderr,
                "usage: %s <rootfs> <uid> <gid> <workdir> <command> [args...]\n",
                argv[0]);
        return 64; /* EX_USAGE */
    }

    const char *rootfs  = argv[1];
    const char *uid_str = argv[2];
    const char *gid_str = argv[3];
    const char *workdir = argv[4];
    const char *command = argv[5];

    /* chroot into the target root. Requires uid 0 (root), so it is done
     * before any privilege drop. */
    if (chroot(rootfs) != 0) {
        fail("chroot");
    }

    /* Change to the working directory inside the new root. Fall back to "/"
     * if it does not exist (matches the engine's cwd -> home -> / fallback;
     * the home is guaranteed to exist by the engine's setup). */
    if (chdir(workdir) != 0) {
        if (chdir("/") != 0) {
            fail("chdir");
        }
    }

    /* Drop supplementary groups (clear the list). */
    if (setgroups(0, NULL) != 0) {
        fail("setgroups");
    }

    /* setgid before setuid: once the real uid is non-zero we can no longer
     * change the group id. */
    if (setgid((gid_t)strtoul(gid_str, NULL, 10)) != 0) {
        fail("setgid");
    }
    if (setuid((uid_t)strtoul(uid_str, NULL, 10)) != 0) {
        fail("setuid");
    }

    /* exec the target. execvp preserves the inherited environment; on success
     * it does not return. The command is always an absolute path within the
     * new root, so PATH is not required. */
    execvp(command, &argv[5]);

    fail("execvp");
}
