.. _auth-command:

=========
``auth``
=========

Manage MicroCeph CephX authentication keys

See :ref:`Rotate CephX authentication keys <rotate-auth-keys>` for the
operational guide: which services restart, how to hand replacement keys to
external consumers, and how to recover from an incomplete rotation.

Usage:

.. code-block:: none

   microceph auth [flags]
   microceph auth [command]

Available commands:

.. code-block:: none

   rotate      Rotate CephX authentication keys to a selected key type
   status      Display CephX key rotation status and blockers

Global options:

.. code-block:: none

   -d, --debug       Show all debug messages
   -h, --help        Print help
       --state-dir   Path to store state information
   -v, --verbose     Show all information messages
       --version     Print version number


``auth rotate``
---------------

The command rotates the keys of all entities the cluster manages (monitors,
managers, OSDs, metadata servers, gateways and managed client credentials) to
the target key type. A full rotation requires ``--key-type``: without it the
target would resolve to the cluster's ``auth_preferred_cipher`` setting —
still ``aes`` on a cluster that never migrated — and the rotation would
report success without changing ciphers or addressing CVE-2025-30156. Only
``--client`` rotations and resumed rotations may omit ``--key-type``. The
rotation runs in the background on the daemon and the command tracks its
progress and reports the final outcome.

Rotating to ``aes256k`` requires every Ceph daemon in the cluster to run a
release with aes256k support (19.2.6, 20.2.4 or newer): complete a rolling
upgrade of all members before rotating keys. This prerequisite is enforced —
in the readiness stage of a full rotation, and before any key is changed for
a ``--client`` rotation — and the command refuses while any daemon runs an
older release, since such a daemon can no longer authenticate once the
credential it consumes is rotated.

``aes`` is also a valid target, re-keying every credential without changing
ciphers (key hygiene, or a deliberate move back to the legacy cipher). A
full rotation to ``aes`` never weakens the cluster's cipher policy for you:
it refuses unless you first permit the legacy cipher yourself (add ``aes``
to ``auth_allowed_ciphers`` and set ``mon_auth_allow_insecure_key true``),
and the ``AUTH_INSECURE_*`` health warnings it raises are the expected end
state of such a run, cleared only when you migrate to ``aes256k``.

The rotation will be paused when a blocker is encountered, for example by
credentials unknown to the snap, incompatible client sessions or a pending
``client.admin`` rotation. Re-running the command with the same key type
resumes the paused rotation.

``client.admin`` is not rotated automatically. Its key is shared beyond this
cluster (it is distributed through the ceph-conf content interface, e.g. to
MicroCloud's LXD, and often copied to other nodes), and holders that already
loaded it into memory cannot re-authenticate once their ticket expires. This
key must be rotated explicitly with ``--client client.admin`` when the user
deems appropriate.

The ``--abort`` flag is used to clear an incomplete rotation (blocked or failed)
so new rotations are accepted again. A rotation that is currently running cannot
be aborted, and aborting does not undo keys that were already rotated.

Usage:

.. code-block:: none

   microceph auth rotate [--key-type TYPE] [--client NAME] [flags]

Flags:

.. code-block:: none

   --abort             Clear an incomplete rotation record so new rotations are accepted again (does not undo keys that were already rotated)
   --client string     Rotate and distribute only the specified client key (--client client.admin runs the protected admin rotation, which the full run does not do automatically)
   --key-type string   Key type/cipher to rotate keys to (required for a full rotation; optional for --client and resumed rotations, where it defaults to auth_preferred_cipher or the record's target)


``auth status``
---------------

Reports the state of the key rotation: ``idle`` (no rotation started or the
last one was aborted), ``in_progress``, ``blocked``, ``failed`` or
``completed``. The output also includes the state of a running rotation,
the target key type, details of the failure (if any) and the key types currently
in use by service and client keys, so a mixed cluster is easy to spot. The
``--json`` flag can be used for machine-readable output.

The saved rotation record — state, stage, blocker (including recovery
instructions) and detail — comes from the cluster database and is shown even
when the Ceph monitors are unreachable; in that case the live key inventory
is reported as unavailable and the cipher distributions are omitted.

Usage:

.. code-block:: none

   microceph auth status [--json]

Flags:

.. code-block:: none

   --json   Output status as JSON
