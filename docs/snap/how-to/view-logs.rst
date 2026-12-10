.. meta::
   :description: How to find and read the MicroCeph daemon logs and the Ceph service logs, and how MicroCeph rotates them.

.. _view-logs:

Viewing MicroCeph logs
======================

MicroCeph writes two kinds of logs on every node: the logs of the MicroCeph daemon itself, which
go to the systemd journal, and the logs of the Ceph services it runs, which go to files under the
snap's data directory. This guide shows where to find each of them and how they are rotated.

MicroCeph daemon logs
---------------------

The MicroCeph daemon (``microcephd``) runs as the ``microceph.daemon`` snap service and logs to the
systemd journal. Read its most recent entries with:

.. code-block:: none

   sudo snap logs microceph.daemon -n 100

Add ``-f`` to follow new entries as they arrive. The same entries are available through
``journalctl``, which is useful for filtering by time:

.. code-block:: none

   sudo journalctl -u snap.microceph.daemon --since "1 hour ago"

Running ``sudo snap logs microceph`` without a service name shows the journal output of every
MicroCeph service on the node.

The amount of detail in these logs is controlled by the MicroCeph log level, see
:ref:`change-log-level`.

Ceph service logs
-----------------

The Ceph services (MON, MGR, OSD, MDS, RGW and the mirroring daemons) write their logs to files in
:file:`/var/snap/microceph/common/logs/`. Each file is named after the Ceph daemon that writes it,
for example:

* :file:`ceph-mon.{hostname}.log`
* :file:`ceph-mgr.{hostname}.log`
* :file:`ceph-mds.{hostname}.log`
* :file:`ceph-osd.{id}.log`
* :file:`ceph-client.radosgw.gateway.log` (the RGW service always runs as
  ``client.radosgw.gateway``, so this name is the same on every node)

When NFS is enabled, the NFS service writes its log to
:file:`/var/snap/microceph/common/logs/ganesha/ganesha.log`.

The Ceph services run as root, so read their log files with ``sudo``:

.. code-block:: none

   sudo tail -n 100 /var/snap/microceph/common/logs/ceph-osd.0.log

Errors that a Ceph service prints to its console, such as start-up failures, are captured in the
journal of the matching snap service. For example, to read the journal of the OSD service:

.. code-block:: none

   sudo snap logs microceph.osd -n 100

The verbosity of the Ceph services is set through the Ceph configuration (for example
``debug_osd``), not through the MicroCeph log level.

Log rotation
------------

MicroCeph rotates the files in :file:`/var/snap/microceph/common/logs/` and
:file:`/var/snap/microceph/common/logs/ganesha/` with ``logrotate``, through the
``microceph.log-rotate`` snap service. The service runs four times a day, shortly after 00:00,
06:00, 12:00 and 18:00, and rotates each log file at most once a day. Seven rotated files are kept
for each log, and all but the most recent rotated file are compressed. You don't need to set up log
rotation for these files yourself.

The daemon logs in the systemd journal are not part of this rotation. Their retention follows the
host's ``journald`` configuration.
