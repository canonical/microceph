.. meta::
   :description: How to enable RADOS Gateway (RGW) or NFS service, or add more MON, MDS and MDS Ceph services in a MicroCeph cluster.

.. _enable-service-instances:

Enable additional service instances
===================================

To ensure a base level of resiliency, MicroCeph will always try to enable a
sufficient number of instances for certain services in the cluster. This
number is set to three by default.

The services affected by this include:

* MON (:external+upstream-ceph:doc:`Monitor service <man/8/ceph-mon>`)
* MDS (:external+upstream-ceph:doc:`Metadata service <man/8/ceph-mds>`)
* MGR (:external+upstream-ceph:doc:`Manager service <mgr/index>`)

Cluster designs that call for extra service instances, however, can be
satisfied by manual means. In addition to the above-listed services, the
following service can be added manually to a node:

* NFS
* RGW (:external+upstream-ceph:doc:`RADOS Gateway service <radosgw/index>`)
* cephfs-mirror

This is the purpose of the :command:`enable` command. It manually enables a
new instance of a service on a node.

The syntax is:

.. code-block:: none

   sudo microceph enable <service> --target <destination> ...

Where the service value is one of 'mon', 'mds', 'mgr', 'nfs-<cluster-id>' and
'rgw'. The destination is a node name as discerned by the output of the
:command:`status` command:

.. code-block:: none

   sudo microceph status

For a given service, the :command:`enable` command may support extra
parameters. These can be discovered by querying for help for the respective
service:

.. code-block:: none

   sudo microceph enable <service> --help

Let's take an example of enabling RGW and NFS services, viewing the possible
extra parameters for both services.

Enable an RGW service
---------------------

First check the status of the cluster to get node names and an overview of
existing services:

.. code-block:: none

   sudo microceph status

   MicroCeph deployment summary:
   - node1-2c3eb41e-14e8-465d-9877-df36f5d80922 (10.111.153.78)
     Services: mds, mgr, mon, osd
     Disks: 3
   - workbook (192.168.29.152)
     Services: mds, mgr, mon
     Disks: 0

View any possible extra parameters for the RGW service:

.. code-block:: none

   sudo microceph enable rgw --help

To enable the RGW service on node1 and specify a value for extra parameter
`port`:

.. code-block:: none

   sudo microceph enable rgw --target node1 --port 8080

By default, RGW listens on every address of the node. To have it listen on a
single address only, for example to keep it off other networks, pass
``--bind-address``. Both the non-SSL and the SSL listeners use that address:

.. code-block:: none

   sudo microceph enable rgw --target node1 --bind-address 10.111.153.78 --port 8080

An empty ``--bind-address`` value is rejected. To have RGW listen on every
address again, run the command without the flag. The target node must run a
MicroCeph version that supports ``--bind-address``; an older node is refused
rather than left listening on every address.

Finally, view cluster status again and verify expected changes:

.. code-block:: none

   sudo microceph status

   MicroCeph deployment summary:
   - node1 (10.111.153.78)
     Services: mds, mgr, mon, rgw, osd
     Disks: 3
   - workbook (192.168.29.152)
     Services: mds, mgr, mon
     Disks: 0

.. _enable-rgw-https:

Configure the HTTPS listener
~~~~~~~~~~~~~~~~~~~~~~~~~~~~

To enable RGW with HTTPS, pass ``--ssl-certificate`` and ``--ssl-private-key``
to ``microceph enable rgw``. Pass each PEM file's contents as a single base64
string, which you can generate with ``base64 -w0``. HTTPS listens on port
443 by default. Use ``--ssl-port`` to select a different port.

.. caution::

   Run the command in a root shell on a trusted MicroCeph cluster member.
   The base64-encoded private key is passed as a command-line argument and
   may appear in local process listings.

To add HTTPS to an existing RGW instance, run ``microceph enable rgw`` with
both TLS flags for the same target. RGW restarts when its listener configuration
changes. If the command reports that RGW is already active, plan for an
interruption on that node. Run ``microceph disable rgw`` for the same target,
then run the enable command with the TLS flags.

Pass the existing ``--port`` value explicitly to keep the HTTP listener. If
you omit ``--port`` when passing both TLS flags, RGW serves HTTPS only. If the
gateway uses a specific listen address, pass its ``--bind-address`` again.

Use the hostname covered by the certificate in your RGW endpoint URL. See
:ref:`rotate-rgw-tls-certificates` for the steps to verify the certificate
served by RGW.

To configure S3 authentication and temporary role credentials, see
:ref:`configure-rgw-ldap` and :ref:`configure-rgw-sts`.

Enable an NFS service
---------------------

View any possible extra parameters for the NFS service:

.. code-block:: none

   sudo microceph enable nfs --help

To enable the NFS service on ``node1``, and specify values for the extra
parameters:

.. code-block:: none

   sudo microceph enable nfs --cluster-id foo-cluster --v4-min-version 2 --target node1

View cluster status again and verify the expected changes:

.. code-block:: none

   MicroCeph deployment summary:
   - node1 (10.111.153.78)
     Services: mds, mgr, mon, nfs.foo-cluster osd
     Disks: 3
   - workbook (192.168.29.152)
     Services: mds, mgr, mon
     Disks: 0

.. note::

   Enabling NFS on multiple nodes with the same ``--cluster-id`` will
   effectively result in the running NFS services to be grouped in the same
   service cluster.

.. caution::

   Nodes in the same NFS service cluster **must** have matching configuration
   (``--v4-min-version``), otherwise MicroCeph will return an error when adding
   new nodes to the cluster.

.. caution::

   A node may join only one NFS service cluster. MicroCeph will return an error
   if there's already a NFS service registered on the node. If a node would
   have to join a different NFS service cluster, it would have to leave the
   original cluster first:

.. code-block:: none

   sudo microceph disable nfs --cluster-id foo-cluster --target node1

After the NFS cluster has been set up, you can create NFS shares. Next will be
a basic example in which we're creating an NFS export and mounting it.

Create a volume:

.. code-block:: none

   sudo microceph.ceph fs volume create foo-vol

Create an NFS export by running the following command:

.. code-block:: none

   sudo microceph.ceph nfs export create cephfs foo-cluster /fs-foo-dir foo-vol

   # Sample output:
   {
     "bind": "/fs-foo-dir",
     "cluster": "foo-cluster",
     "fs": "foo-vol",
     "mode": "RW",
     "path": "/"
   }

A client may now mount the NFS share. They will first need the ``nfs-common``
package:

.. code-block:: none

   sudo apt install nfs-common

Finally, the client will be able to mount the NFS share:

.. code-block:: none

   sudo mount -o rw -t nfs "nfs-bind-address:/fs-foo-dir /mnt

.. _enable-cephfs-mirror-daemon:

Enable cephfs-mirror service
-----------------------------

View any possible extra parameters for the ``cephfs-mirror`` service:

.. code-block:: none

   sudo microceph enable cephfs-mirror --help

To enable the ``cephfs-mirror`` service on ``node1``:

.. code-block:: none

   sudo microceph enable cephfs-mirror --target node1

View cluster status again and verify the expected changes:

.. code-block:: none

   MicroCeph deployment summary:
   - node1 (10.111.153.78)
     Services: mds, mgr, mon, cephfs-mirror, osd
     Disks: 3
   - workbook (192.168.29.152)
     Services: mds, mgr, mon
     Disks: 0

.. note::

   At the moment, the ``cephfs-mirror`` service can only be enabled once per cluster.
