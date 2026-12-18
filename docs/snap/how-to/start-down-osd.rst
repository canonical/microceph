.. meta::
   :description: How to bring a stopped MicroCeph OSD back up without restarting the other OSDs on the same node.

.. _start-down-osd:

Bring a down OSD back up
========================

All the OSDs of a MicroCeph node run under a single snap service,
``microceph.osd``. Restarting that service stops and starts every OSD on the
node, which briefly takes all of the node's storage offline. When only one OSD
has stopped, you can instead reload the service: a reload starts the OSDs of
the node that are not running and leaves the running ones alone.

Find the down OSD
-----------------

List the OSDs and their state with the (native Ceph) :command:`ceph osd tree`
command:

.. code-block:: none

   sudo ceph osd tree

Sample output:

.. code-block:: none

   ID  CLASS  WEIGHT   TYPE NAME         STATUS  REWEIGHT  PRI-AFF
   -1         5.45820  root default
   -3         5.45820      host node-01
    0    hdd  1.81940          osd.0         up   1.00000  1.00000
    1    hdd  1.81940          osd.1       down         0  1.00000
    2    hdd  1.81940          osd.2         up   1.00000  1.00000

Here ``osd.1`` is down. The ``host`` line above it names the node it runs
on. The ``LOCATION`` column of :command:`microceph disk list` gives the same
information.

Before starting the OSD again, find out why it stopped. A failed or missing
disk, for instance, will stop it again. The recent output of the OSD service
on that node can help:

.. code-block:: none

   sudo snap logs microceph.osd -n 100

Start the OSD
-------------

On the node that hosts the down OSD, reload the OSD service:

.. code-block:: none

   sudo snap restart --reload microceph.osd

This runs the reload action of the service instead of a full restart. The
service then looks at each OSD of the node, unlocks it first if it uses
:ref:`full disk encryption <enable-fde>`, and starts every OSD whose daemon
is not running. OSDs that are already running keep serving I/O.

The equivalent systemd command is:

.. code-block:: none

   sudo systemctl reload snap.microceph.osd.service

Check that the OSD is back up:

.. code-block:: none

   sudo ceph osd tree

An OSD that Ceph marked ``out`` automatically, after it had been down for a
while, is marked ``in`` again on its own once it comes back up. If the OSD was
marked out by hand, mark it back in:

.. code-block:: none

   sudo ceph osd in osd.1

.. note::

   The reload only starts OSDs whose daemon is not running. An OSD that is
   reported ``down`` while its daemon still runs on the node is not touched by
   a reload. To restart such an OSD, restart the whole service with
   :command:`sudo snap restart microceph.osd`, which stops and starts every OSD
   on the node. To keep Ceph from rebalancing data while the node's OSDs are
   down, first :ref:`put the node in maintenance mode
   <perform-cluster-maintenance>`, which sets the ``noout`` flag by default,
   and take it out of maintenance mode once the OSDs are back up.
