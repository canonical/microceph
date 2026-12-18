.. meta::
   :description: Reference for the MicroCeph cluster database: how to inspect it with microceph cluster sql and what each table holds.

.. _cluster-database:

Cluster database
================

MicroCeph keeps its cluster state in a distributed SQLite database (dqlite)
that MicroCluster replicates to every member. The ``microceph cluster sql``
command runs queries against it, and is useful to see what MicroCeph has
recorded about members, services and disks when troubleshooting a cluster.

.. warning::

   The database is the source of truth for the cluster. Statements that
   modify it (``INSERT``, ``UPDATE``, ``DELETE`` and so on) take effect on
   every member at once and can leave the cluster in a state MicroCeph cannot
   recover from. Prefer read-only ``SELECT`` queries.

   The ``config`` table stores the Ceph admin key, so treat query output and
   database dumps as sensitive.

Inspecting the database
-----------------------

List the tables:

.. code-block:: none

   sudo microceph cluster sql "SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name"

Print the ``CREATE`` statement of a single table, which lists its columns:

.. code-block:: none

   sudo microceph cluster sql "SELECT sql FROM sqlite_master WHERE name = 'disks'"

Print the schema of the whole database:

.. code-block:: none

   sudo microceph cluster sql .schema

``.dump`` prints the schema followed by the data of every table. Pass ``-``
instead of a query to read the query from standard input.

Each statement in a query separated by ``;`` runs in its own transaction, and
only statements that begin with ``SELECT`` print rows. Other statements, such
as ``PRAGMA``, report the number of rows they affected instead.

MicroCluster tables
-------------------

These tables belong to MicroCluster, the clustering library that MicroCeph is
built on:

``core_cluster_members``
   One row per cluster member: its name, address, certificate and role. The
   ``member_id`` column of the MicroCeph tables refers to the ``id`` column
   of this table.

``core_token_records``
   Pending join tokens issued by ``microceph cluster add``.

``schemas``
   The schema updates applied to the database.

MicroCeph tables
----------------

``config``
   Cluster-wide key and value pairs that MicroCeph needs to render
   ``ceph.conf`` and the admin keyring on each member, such as ``fsid``,
   ``public_network``, ``keyring.client.admin`` and one ``mon.host.<member>``
   entry per monitor. Settings changed with ``microceph cluster config set``
   are stored by Ceph itself and do not appear here.

``services``
   The services placed on each member, one row per member and service
   (``mon``, ``mgr``, ``mds``, ``rgw`` and so on). OSDs are recorded in
   ``disks`` instead.

``disks``
   The OSDs of each member. The ``id`` column is the OSD number and ``path``
   is the device the OSD was created on. ``removing_since`` is non-zero while
   the OSD is being removed.

``client_config``
   The settings written to the ``[client]`` section of ``ceph.conf`` by
   ``microceph client config set``. A row whose ``member_id`` is ``NULL``
   applies to every member.

``remote``
   Remote clusters imported with ``microceph remote import``, used for
   replication.

``service_groups`` and ``grouped_services``
   Services that run as a group across several members, such as NFS
   clusters. ``service_groups`` holds one row per group and its
   configuration, and ``grouped_services`` records which members run a
   service of that group.

``host_tags``
   Per-member key and value metadata, such as the ``availability-zone`` set
   with ``--availability-zone`` at bootstrap or join time.

``rgw_frontends``
   The RGW ports last applied on each member.

``cluster_lifecycle``
   A single row that tracks whether Ceph has been bootstrapped on the
   cluster, for deployments that bootstrap Ceph separately from MicroCluster.

``placement_policy``
   A single row holding the declarative service placement policy, when one
   is in use, and the reason the last placement request was refused.

``failure_domain_lock``
   A single row that serialises changes to the CRUSH failure domain across
   members.
