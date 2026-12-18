.. meta::
   :description: How to remove a permanently failed node from a MicroCeph cluster, clean up its Ceph services and OSDs, and join a replacement node.

.. _recover-failed-node:

Recover from a failed node
==========================

When a node is lost for good, for example because of a hardware failure, the
usual removal procedure does not work: :command:`microceph disk remove` and
:command:`microceph cluster remove` both need to contact the node. This guide
shows how to remove such a node from the cluster and how to join a replacement.

Ceph keeps copies of the data on the other nodes and restores the missing ones
once the replacement is in place, so you don't need a backup of the failed node
to follow this guide.

.. caution::

   Only follow this guide if the node is not coming back. If it is only
   temporarily offline, bring it back up instead. If only a disk failed, see
   :ref:`remove-disk`.

The examples assume a three node cluster in which ``node-03`` failed. Run all
commands on one of the remaining nodes unless stated otherwise.

Check the cluster
-----------------

Check that the remaining monitors still form a quorum, and find out which
OSDs were on the failed node:

.. code-block:: none

   sudo ceph status
   sudo ceph osd tree

The OSDs of the failed node are listed as ``down`` under its host name. The
rest of this guide assumes that this is only ``osd.2``.

Then check that all data is still available:

.. code-block:: none

   sudo ceph health detail

.. warning::

   Don't continue if placement groups are reported as ``inactive``, ``down`` or
   ``incomplete``, or if objects are reported as ``unfound``. In that case the
   disks of the failed node may hold the only copy of some data, and purging
   its OSDs can make the loss permanent.

Remove the node from MicroCeph
------------------------------

Remove the node with the ``--force`` flag, which lets the removal proceed even
though the node cannot be contacted:

.. code-block:: none

   sudo microceph cluster remove node-03 --force

This also removes the services and disks of the node from the MicroCeph
database. It can take a few minutes if the node does not respond at all. If
the command times out, run it again on another remaining node.

Verify that the node is gone:

.. code-block:: none

   sudo microceph status

Remove the node from Ceph
-------------------------

The failed node could not clean up after itself, so Ceph still knows about its
monitor and OSDs. If the node ran a monitor, remove it:

.. code-block:: none

   sudo ceph mon remove node-03

Purge each OSD of the failed node:

.. code-block:: none

   sudo ceph osd purge osd.2 --yes-i-really-mean-it

Finally, remove the empty host entry from the CRUSH map:

.. code-block:: none

   sudo ceph osd crush remove node-03

Join a replacement node
-----------------------

The replacement can have the same name as the failed node or a new one. If you
reuse the old machine and MicroCeph is still installed on it, first remove the
old installation **on that machine**, so that it does not start with its old
state:

.. code-block:: none

   sudo snap remove microceph --purge

Install MicroCeph on the replacement from the same channel as the other nodes,
then generate a token on one of the remaining nodes:

.. code-block:: none

   sudo microceph cluster add node-03

**On the replacement node**, join the cluster with that token and add the disks.
If the cluster uses availability zones, pass ``--availability-zone`` to
:command:`cluster join` as well:

.. code-block:: none

   sudo microceph cluster join <token>
   sudo microceph disk add /dev/sdb --wipe

.. warning::

   The ``--wipe`` flag erases the disk. Leave it out if the disk is new.

MicroCeph enables the MON, MGR and MDS services on the new node if fewer than
three nodes run them. Other services that ran on the failed node, such as RGW,
need to be enabled again, see :ref:`enable-service-instances`.

Check the result
----------------

Ceph now copies the missing data to the new OSDs. Follow the progress until all
placement groups are ``active+clean``:

.. code-block:: none

   sudo ceph status
