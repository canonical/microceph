.. meta::
   :description: Reference for the microceph cluster command and its subcommands, including the roles and statuses that microceph cluster list reports.

===========
``cluster``
===========

Manages the MicroCeph cluster.

Usage:

.. code-block:: none

   microceph cluster [flags]
   microceph cluster [command]

Available commands:

.. code-block:: none

   add                    Generates a token for a new server
   bootstrap              Sets up a new cluster
   bootstrap-ceph         Bootstrap Ceph on an existing Microcluster member
   config                 Manage Ceph Cluster configs
   export                 Generates cluster token for given Remote cluster
   join                   Joins an existing cluster
   list                   List servers in the cluster
   maintenance            Enter or exit the maintenance mode.
   migrate                Migrate automatic services from one node to another
   remove                 Removes a server from the cluster
   sql                    Runs a SQL query against the cluster database


Global options:

.. code-block:: none

   -d, --debug       Show all debug messages
   -h, --help        Print help
       --state-dir   Path to store state information
   -v, --verbose     Show all information messages
       --version     Print version number

``add``
-------

Generates a token for a new server

Usage:

.. code-block:: none

   microceph cluster add <NAME> [flags]


``bootstrap``
-------------

Sets up a new cluster

Usage:

.. code-block:: none

   microceph cluster bootstrap [flags]

Flags:

.. code-block:: none

   --availability-zone string Availability zone for failure domain distribution.
   --microceph-ip      string Network address microceph daemon binds to.
   --mon-ip            string Public address for bootstrapping ceph mon service.
   --public-network    string Comma-delimited list of CIDRs for the Ceph public network (Ceph daemons bind addresses).
   --cluster-network   string Comma-delimited list of CIDRs for the Ceph cluster network (OSD replication/recovery traffic).
   --default-cipher    string Default cipher for CephX keys: 'aes' or 'aes256k' (AES-256). Defaults to AES-256 when supported, otherwise Ceph's default is left unchanged.
   --v2-only                  Whether to support V2 messenger only or both V1 and V2.
   --defer-ceph               Initialize Microcluster only and defer Ceph bootstrap. Ceph bootstrap flags (--mon-ip, --public-network, --cluster-network, --v2-only, --default-cipher) cannot be used with this option; pass them to 'cluster bootstrap-ceph' instead.

``bootstrap-ceph``
------------------

Bootstrap Ceph on an existing Microcluster member.
This is used after a deferred bootstrap (``cluster bootstrap --defer-ceph``) to
complete the Ceph bootstrap on a specific member.

Usage:

.. code-block:: none

   microceph cluster bootstrap-ceph [flags]

Flags:

.. code-block:: none

   --availability-zone   string Availability zone for the bootstrap target host.
   --cluster-network     string Comma-delimited list of CIDRs for the Ceph cluster network (OSD replication/recovery traffic).
   --default-cipher      string Default cipher for CephX keys: 'aes' or 'aes256k' (AES-256). Defaults to AES-256 when supported, otherwise Ceph's default is left unchanged.
   --force                      Recover from a stale in_progress bootstrap state (reset to failed then retry). Not for normal use. Must not be used while a live bootstrap may be running on another member.
   --mon-ip             string Public address for bootstrapping ceph mon service.
   --public-network     string Comma-delimited list of CIDRs for the Ceph public network (Ceph daemons bind addresses).
   --target             string Target Microcluster member name for Ceph bootstrap (required).
   --v2-only                   Whether to support V2 messenger only or both V1 and V2.

.. warning::

   ``--force`` resets **any** ``in_progress`` lifecycle row, including one
   belonging to a genuinely live bootstrap running on another member. Using
   ``--force`` while a live bootstrap is in progress can cause two members to
   race to bootstrap divergent Ceph clusters. Only use ``--force`` to recover
   from a stale ``in_progress`` state left behind by a crashed or stuck
   daemon, and only after confirming no bootstrap is running elsewhere in the
   cluster.

``config``
----------

Manages Ceph Cluster configs.

Usage:

.. code-block:: none

   microceph cluster config [flags]
   microceph cluster config [command]

Available Commands:

.. code-block:: none

   get         Get specified Ceph Cluster config
   list        List all set Ceph level configs
   reset       Clear specified Ceph Cluster config
   set         Set specified Ceph Cluster config


``config get``
--------------

Gets specified Ceph Cluster config.

Usage:

.. code-block:: none

   microceph cluster config get <key> [flags]


``config list``
---------------

Lists all set Ceph level configs.

Usage:

.. code-block:: none

   microceph cluster config list [flags]


``config reset``
----------------

Clears specified Ceph Cluster config.

Usage:

.. code-block:: none

   microceph cluster config reset <key> [flags]

Flags:

.. code-block:: none

   --wait           Wait for required ceph services to restart post config reset.
   --skip-restart   Don't perform the daemon restart for current config.


``config set``
--------------

Sets specified Ceph Cluster config.

Usage:

.. code-block:: none

   microceph cluster config set <Key> <Value> [flags]


Flags:

.. code-block:: none

   --wait           Wait for required ceph services to restart post config set.
   --skip-restart   Don't perform the daemon restart for current config.


``export``
----------

Generates cluster token for Remote cluster with given name.

Usage:

.. code-block:: none

   microceph cluster export <remote-name> [flags]

Flags:

.. code-block:: none

   --json   output as json string

``join``
--------

Joins an existing cluster.

Usage:

.. code-block:: none

   microceph cluster join <TOKEN> [flags]

Flags:

.. code-block:: none

   --availability-zone string Availability zone for failure domain distribution.
   --microceph-ip      string Network address microceph daemon binds to.
   --defer-ceph               Join Microcluster only and defer Ceph join auto-placement.


``list``
--------

Lists servers in the cluster.

Usage:

.. code-block:: none

   microceph cluster list [flags]

Flags:

.. code-block:: none

   -f, --format string   Format (csv|json|table|yaml|compact) (default "table")

The output has one row per cluster member, with the columns ``NAME``,
``ADDRESS``, ``ROLE``, ``FINGERPRINT`` and ``STATUS``.

``ROLE`` is the member's role in the dqlite database that MicroCeph uses to
store its own configuration and state. It is not related to the Ceph services
(such as MON, MGR or OSD) that run on the member; use ``microceph status`` to
see those. The roles are:

* ``voter``: keeps a copy of the database and takes part in leader elections
  and in committing changes. A majority of the voters must be reachable for
  the database to accept changes. A cluster has at most three voters.
* ``stand-by``: keeps a copy of the database but does not vote. A cluster has
  at most three stand-by members.
* ``spare``: does not keep a copy of the database and does not vote.
* ``PENDING``: the member has just joined or bootstrapped the cluster and has
  not been given one of the roles above yet. This role is temporary.

Roles are reassigned automatically as members join, leave or become
unreachable, for example by promoting a ``stand-by`` member to ``voter`` when
a voter is lost. The role of a member can therefore change over time.

``STATUS`` is the result of a readiness check that the member where you run
the command sends to the MicroCeph daemon (microcephd) of each member, at the
address shown in ``ADDRESS``. It reflects the state of that daemon only, not
of the host or of its Ceph services, so a member can be ``UNREACHABLE`` even
though it answers ping and its Ceph services are up in ``ceph -s``. The
statuses are:

* ``ONLINE``: the daemon answered and is ready.
* ``UNREACHABLE``: the daemon did not answer within 30 seconds, could not be
  reached at ``ADDRESS`` from the member where you ran the command, or is not
  ready yet (for example, because it is still starting).
* ``UPGRADING`` and ``NEEDS UPGRADE``: shown while a refresh is in progress
  and the members run different MicroCeph versions. ``NEEDS UPGRADE`` marks a
  member that still runs the older version and must be refreshed, and
  ``UPGRADING`` marks a member that already runs the new version and waits for
  the others.


``maintenance``
---------------

Enter or exit the maintenance mode.

Usage:

.. code-block:: none

   microceph cluster maintenance [flags]
   microceph cluster maintenance [command]

Available Commands:

.. code-block:: none

   enter       Enter maintenance mode.
   exit        Exit maintenance mode.


``maintenance enter``
---------------------

Enter maintenance mode.

Usage:

.. code-block:: none

   microceph cluster maintenance enter <NODE_NAME> [flags]

Flags:

.. code-block:: none

   --check-only     Only run the preflight checks (mutually exclusive with --ignore-check).
   --dry-run        Dry run the command.
   --force          Force to enter maintenance mode.
   --ignore-check   Ignore the the preflight checks (mutually exclusive with --check-only).
   --set-noout      Stop CRUSH from rebalancing the cluster. (default true)
   --stop-osds      Stop the OSDS when entering maintenance mode.


``maintenance exit``
--------------------

Exit maintenance mode.

Usage:

.. code-block:: none

   microceph cluster maintenance exit <NODE_NAME> [flags]

Flags:

.. code-block:: none

   --check-only     Only run the preflight checks (mutually exclusive with --ignore-check).
   --dry-run        Dry run the command.
   --ignore-check   Ignore the the preflight checks (mutually exclusive with --check-only).


``migrate``
-----------

Migrates automatic services from one node to another.

Usage:

.. code-block:: none

   microceph cluster migrate <SRC> <DST> [flags]


``remove``
----------

Removes a server from the cluster.

Syntax:

.. code-block:: none

   microceph cluster remove <NAME> [flags]


Flags:

.. code-block:: none

   -f, --force   Forcibly remove the cluster member


``sql``
-------

Runs a SQL query against the cluster database.

Usage:

.. code-block:: none

   microceph cluster sql <query> [flags]
