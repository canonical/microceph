.. meta::
   :description: How to upgrade a MicroCeph cluster to a new major Ceph release, including preparing CephFS file systems before the snap refresh.

.. _major-upgrades:

Major Upgrades
===============

This guide provides step-by-step instructions on how to upgrade your MicroCeph cluster to a new major release. 

Follow these steps carefully to prevent to ensure a smooth transition.

In the code examples below an upgrade to the Squid stable
release is shown. The procedure should apply to any major release
upgrade in a similar way however.



Procedure
---------


Prerequisites
~~~~~~~~~~~~~

Firstly, before initiating the upgrade, ensure that the cluster is healthy. Use the below command to check the cluster health:

.. code-block:: none

    sudo ceph -s

.. note::
   
   Do not start the upgrade if the cluster is unhealthy.


Then, review the :ref:`release notes <release-notes>` to check for any version-specific information.
Also consult the :external+upstream-ceph:doc:`upstream Ceph release notes <releases/index>` for the target version, and check the
:external+ubuntu-release-notes:doc:`Ubuntu release notes <index>` for any relevant information.


Optional but Recommended: Preparation Steps
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Carry out these precautionary steps before initiating the upgrade:

1. **Back up your data**: as a general precaution, it is recommended to take a backup of your data (such as stored S3 objects, RBD volumes, or CephFS filesystems).

2. **Prevent OSDs from dropping out of the cluster**: Run the following command to avoid OSDs from unintentionally dropping out of the cluster during the upgrade process:

.. code-block:: none

   sudo ceph osd set noout


Preparing CephFS File Systems
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

If the cluster serves CephFS, prepare each file system before refreshing the
snap. Ceph expects MDS daemons to be upgraded while each file system has a
single active rank and no standby-replay daemons, as described in the
:external+upstream-ceph:doc:`upstream CephFS upgrade guide <cephfs/upgrading>`.
If a file system still has standby-replay enabled or more than one active rank,
the active MDS may not fail over while the nodes are refreshed and the upgrade
can stall.

List the file systems in the cluster:

.. code-block:: none

   sudo ceph fs ls

Then, for each file system, note its current ``max_mds`` value and whether
``allow_standby_replay`` appears in its flags, so that you can restore them
after the upgrade:

.. code-block:: none

   sudo ceph fs get <fs_name> | grep -E "max_mds|flags"

Disable standby-replay and reduce the file system to a single active rank:

.. code-block:: none

   sudo ceph fs set <fs_name> allow_standby_replay false
   sudo ceph fs set <fs_name> max_mds 1

Before going on, wait until ``ceph status`` reports a single active MDS for each
file system:

.. code-block:: none

   sudo ceph status


Upgrading Each Cluster Node
~~~~~~~~~~~~~~~~~~~~~~~~~~~

If your cluster is healthy, proceed with the upgrade by refreshing the snap on each node using the following command:

.. code-block:: none
   
   sudo snap refresh microceph --channel squid/stable

Be sure to perform the refresh on every node in the cluster.

Verifying the Upgrade
~~~~~~~~~~~~~~~~~~~~~

Once the upgrade process is done, verify that all components have been upgraded correctly. Use the following command to check:

.. code-block:: none
   
   sudo ceph versions


Unsetting Noout
~~~~~~~~~~~~~~~

If you had previously set noout, unset it with this command:

.. code-block:: none
   
   sudo ceph osd unset noout


Restoring CephFS Settings
~~~~~~~~~~~~~~~~~~~~~~~~~

If you prepared CephFS file systems before the upgrade, restore the values you
noted for each of them. Set ``max_mds`` back to its original value, and only
enable standby-replay again if it was enabled before:

.. code-block:: none

   sudo ceph fs set <fs_name> max_mds <original_max_mds>
   sudo ceph fs set <fs_name> allow_standby_replay true


You have now successfully upgraded your Ceph cluster.


