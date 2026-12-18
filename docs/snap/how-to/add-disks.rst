.. meta::
   :description: How to add disks to the nodes of a running MicroCeph cluster, and how to replace a disk with a larger one without losing redundancy.

.. _add-disks:

Add disks or replace them with larger ones
==========================================

You can grow the storage of a running MicroCeph cluster in two ways: add more
disks to its nodes, or replace existing disks with larger ones. Ceph moves
data onto new disks on its own, so both work while the cluster stays online.

The following resources provide extra context:

* the :ref:`cluster scaling explanation <cluster-scaling>`
* the :ref:`disk command reference <disk-command>`
* the :ref:`disk removal guide <remove-disk>`

Keep the nodes uniform
----------------------

With the default replication factor of 3 and a host level failure domain,
Ceph keeps one copy of each object on each of three nodes. The node with the
least free space then limits how much data the whole cluster can hold, so add
disks of a similar size to every node rather than to a single one. See
:ref:`cluster-scaling` for details.

Add disks to the nodes
----------------------

On **each** node that gets a new disk, list the disks that MicroCeph can use:

.. code-block:: none

   sudo microceph disk list

The new disk appears under ``Available unpartitioned disks on this system``.
Add it as an OSD with the :command:`disk add` command:

.. code-block:: none

   sudo microceph disk add /dev/sdc

MicroCeph refuses a disk that already holds data. If the disk was used before
and its contents can be erased, add ``--wipe``. To encrypt the new OSD, add
``--encrypt`` (see :ref:`enable-fde`).

Ceph then moves part of the existing data onto the new OSD. Follow the
progress with the (native Ceph) :command:`ceph status` command and wait for
all placement groups to be ``active+clean``:

.. code-block:: none

   sudo ceph status

To see how much data each OSD holds, run:

.. code-block:: none

   sudo ceph osd df tree

Replace a disk with a larger one
--------------------------------

MicroCeph has no command to grow an existing OSD. To use a larger disk, add
it as a new OSD and then remove the old one. Do one disk at a time and wait
for the cluster to be healthy before you move on to the next disk.

Adding the new disk first matters. If you remove the only OSD of a node
before its replacement is in place, the node no longer counts towards the
failure domain, and on a three node cluster :command:`disk remove` asks to
downgrade the failure domain from host to OSD level.

1. On the node that holds the old disk, add the new disk as described in
   `Add disks to the nodes`_, and wait for ``ceph status`` to report all
   placement groups ``active+clean``.

2. Find the ID of the OSD that uses the old disk. The ``PATH`` and
   ``LOCATION`` columns of :command:`microceph disk list` show which disk and
   node each OSD uses:

   .. code-block:: none

      sudo microceph disk list

   The rest of this procedure assumes the old disk is ``osd.4``.

3. Remove the old OSD:

   .. code-block:: none

      sudo microceph disk remove osd.4

   :command:`disk remove` moves the data off the OSD and waits until Ceph
   reports it safe to destroy before it purges it. By default it gives up
   after 1800 seconds. A large disk can take longer to drain, so either raise
   the limit with ``--timeout``, or drain the OSD before you remove it:

   .. code-block:: none

      sudo ceph osd crush reweight osd.4 0

   Then repeat the following command until it reports that the OSD is safe
   to destroy, and run :command:`disk remove` afterwards:

   .. code-block:: none

      sudo ceph osd safe-to-destroy osd.4

4. Check that the old OSD is gone and that the cluster is healthy:

   .. code-block:: none

      sudo ceph osd tree
      sudo ceph status

You can now detach the old disk from the node.
