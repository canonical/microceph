.. meta::
   :description: Rotate MicroCeph CephX authentication keys to a new cipher: which services restart, how to hand replacement keys to external consumers, and how to recover from a partial distribution or a failed rotation.

.. _rotate-auth-keys:

Rotate CephX authentication keys
================================

The ``microceph auth rotate`` command rotates the cluster's CephX
authentication keys to a new key type, for example to migrate all keys to the
``aes256k`` cipher. See :ref:`the auth command reference <auth-command>` for
the command syntax. This guide covers the operational side: which services
restart, what external consumers need, and how to recover when a rotation
does not complete.

Prerequisites
-------------

- Complete the rolling upgrade of every cluster member first. Rotating to
  ``aes256k`` is refused while any daemon in the cluster runs a release
  without aes256k support (19.2.6, 20.2.4 or newer): such a daemon can no
  longer authenticate once the credential it consumes is rotated.
- The cluster should be healthy: ``sudo microceph.ceph -s`` shows all
  monitors in quorum.

Which services restart
----------------------

A full rotation (``sudo microceph auth rotate``) restarts Ceph daemons one
member at a time:

- Each monitor restarts and must re-enter quorum before the rotation
  proceeds.
- The manager, metadata server and OSD daemons stop, have their keys rotated
  and keyrings replaced, and start again. OSDs are marked down first, and
  every OSD is verified back up before the rotation proceeds.
- For each managed client credential, the service consuming it is reloaded:
  RGW (``microceph.rgw``), the RBD mirror (``microceph.rbd-mirror``) and
  CephFS mirror (``microceph.cephfs-mirror``) daemons, and NFS Ganesha
  (``microceph.nfs``). The replacement keyring is deployed to every consuming
  member before any of them is reloaded, and the rotation confirms that each
  reloaded daemon re-authenticates with the new key.

A targeted rotation (``sudo microceph auth rotate --client <name>``) only
reloads the service consuming that credential. Rotating ``client.admin``
restarts nothing: only the keyring files and the shared database entry for
the admin key change.

External consumers
------------------

Credentials held outside MicroCeph's control are never rotated automatically;
a full rotation pauses and names them as blockers instead. Typical examples
are keyrings exported to another cluster (``client.<remote>``), keys
deployed to external applications such as OpenStack, CephFS NFS export
credentials (``client.nfs.<cluster-id>.<fs-name>.<hash>``, created by
``ceph nfs export create cephfs``), whose keys belong to the export
configuration rather than to a member's keyring, and operator-created
credentials under the ``client.bootstrap-`` prefix — the prefix is not
reserved, so only the bootstrap identities Ceph itself creates
(``client.bootstrap-osd``, ``-mgr``, ``-mds``, ``-rgw``, ``-rbd`` and
``-rbd-mirror``) are rotated; any other, such as a ``client.bootstrap-backup``
kept in a saved keyring, is reported for manual rotation.

To hand over a replacement key manually:

.. code-block:: none

   # Rotate the credential (mints with the cluster's preferred cipher)
   sudo microceph.ceph auth rotate client.cinder

   # Produce the updated keyring for the external consumer
   sudo microceph.ceph auth get client.cinder

Deliver the new keyring to the external consumer and restart the application
using it, then resume the paused rotation by re-running the command. For an
NFS export credential the consumer is the export itself: rotate the key as
above and update the export to use it (see ``ceph nfs export --help``), then
resume the rotation.

The ``client.admin`` key is a special case: it is distributed through the
``ceph-conf`` content interface (see :ref:`Snap content interface for
MicroCeph <snap-content-interface>`) and is often copied to other nodes, so a
full rotation deliberately skips it. Rotate it explicitly with ``sudo
microceph auth rotate --client client.admin`` once you are ready to update
its holders:

- Replace copies of the keyring made on other nodes. On MicroCeph members the
  files under ``/var/snap/microceph/current/conf/`` (``ceph.keyring`` and
  ``ceph.client.admin.keyring``) are updated for you.
- Restart or reload applications that already loaded the old key into
  memory — for example the LXD instance of a MicroCloud deployment connected
  through the ``ceph-conf`` content interface. Such holders cannot
  re-authenticate with the old key once their existing ticket expires.

Recovering from a partial distribution
--------------------------------------

When a rotation cannot reach every consumer it stops instead of stranding a
member on a revoked key. Check where it stopped with:

.. code-block:: none

   sudo microceph auth status

What to repair depends on how far the rotation got:

- **A member did not receive the replacement key** (the run fails while
  staging, before any commit): nothing is explicitly committed, so the old
  key is still active — *for now*. The pending key already exists in the
  cluster's auth database, and Ceph promotes it to the active position the
  first time a consumer that received it authenticates with it (first-use
  promotion). Until the rotation is re-run, avoid restarting consumers of
  the staged credential: a staged member that restarts promotes the key,
  and from then on any member still holding the old keyring loses access on
  *its* next restart — its fresh authentication with the retired key is
  rejected. Repair the cause of the staging failure and re-run the rotation
  promptly: it re-stages the key on every consumer, commits, and reloads
  them all, restoring access for any member that lost it.
- **A member received the key but its service did not reload** (the blocker
  says a member "did not activate", or that activation failed): the
  replacement keyring is already on that member's disk. Fix what prevented
  the reload, then either re-run the rotation or reload the service by
  hand, for example ``sudo snap restart microceph.rgw``; the daemon loads
  the staged keyring and re-authenticates.

  Activation stops at the first failing member, and the member coordinating
  the rotation reloads its own services last — so members that were never
  attempted (the coordinator included) are in the same state as the failed
  one: still running with the previous key in memory, with the replacement
  keyring already staged on disk. They keep serving until their tickets
  expire, and re-running the rotation reloads them together with the
  repaired member; nothing was skipped permanently.
- **A daemon-stage step failed** (mon, mgr, osd or mds rotation): re-run the
  rotation. It resumes where it stopped and skips the members that already
  completed.

After a repair and re-run, verify the affected members both have and use the
replacement key: compare ``sudo microceph.ceph auth get-key <entity>`` with
the keyring file on the member (for example
``/var/snap/microceph/current/conf/radosgw/keyring``), and confirm the
restarted daemon re-authenticated — it appears in the service list of
``sudo microceph.ceph -s``, which requires a successful authentication, and
``sudo microceph auth status`` reports the credential at the target cipher.

Resume or abort
---------------

Re-running ``sudo microceph auth rotate`` (with the same key type, or none)
resumes an incomplete rotation: completed stages and already-rotated members
and credentials are skipped. Resume is almost always the right choice once
the blocker is repaired.

``sudo microceph auth rotate --abort`` instead clears the rotation record so
a different rotation can start. As the command's help warns, aborting does
not undo keys that were already rotated: they remain in use and keep working,
and the cluster's cipher configuration stays as the run left it — a run
aborted before completion has not disallowed the old cipher, so the cluster
keeps accepting both. A rotation that is actually running cannot be aborted.

For example, say the rotation is blocked because member ``node-c`` is down
for hardware repairs and you decide to postpone rather than repair it now:

.. code-block:: none

   sudo microceph auth status
   # State: blocked
   # Blocker: consumer member node-c did not activate the rotated credential ...

   # Postpone: clear the record (rotated keys keep working)
   sudo microceph auth rotate --abort

   # ... after node-c is repaired, start over:
   sudo microceph auth rotate --key-type aes256k

The admin recovery credential
-----------------------------

Rotating ``client.admin`` first creates a recovery credential named
``client.admin-backup-<id>`` (full privileges) with its keyring stored
readable only by root at
``/var/snap/microceph/current/conf/client.admin-backup-<id>.keyring``. The
credential is removed automatically once the new admin key is verified. If
the rotation fails after that point, the backup is deliberately kept and the
error message names it: it is your way back in.

If the new ``client.admin`` key does not work, confirm access with the backup
credential:

.. code-block:: none

   sudo microceph.ceph --name client.admin-backup-<id> \
     --keyring /var/snap/microceph/current/conf/client.admin-backup-<id>.keyring \
     auth ls

Then repair the cause of the failure (for example keyring distribution to a
member) and re-run ``sudo microceph auth rotate --client client.admin`` to
finish the rotation.

Once the new admin key is verified and every external holder works with it,
remove the retained recovery credential and its keyring file:

.. code-block:: none

   sudo microceph.ceph auth del client.admin-backup-<id>
   sudo rm /var/snap/microceph/current/conf/client.admin-backup-<id>.keyring

Keep the backup until then: it is the only credential guaranteed to work if
the admin key handover went wrong.
