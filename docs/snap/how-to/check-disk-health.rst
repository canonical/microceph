.. meta::
   :description: How to check the SMART health of MicroCeph OSD disks, and why Ceph device health monitoring and the Dashboard Device health view report errors.

.. _check-disk-health:

Checking disk health
====================

Ceph can monitor the health of the disks backing your OSDs. Each OSD runs
``smartctl``, from the smartmontools package, against its device, and the Ceph
Manager ``devicehealth`` module stores the results. These SMART metrics feed the
Dashboard's *Device health* view, the ``ceph device`` health commands, disk life
expectancy predictions, and the device health alerts.

The MicroCeph snap does not ship smartmontools, and its strict confinement keeps
the OSDs from running a ``smartctl`` installed on the host. This guide explains
what that means for device health monitoring, and how to check disk health from
the host instead.

Device health in Ceph
---------------------

Because the OSDs cannot run ``smartctl``, Ceph does not collect SMART metrics
in a MicroCeph cluster:

* The Dashboard's *Device health* view shows an error such as:

  .. code-block:: none

     Smartctl has received an unknown argument (error code -22). You may be using
     an incompatible version of smartmontools. Version >= 7.0 of smartmontools is
     required to successfully retrieve data.

  This message is shown even when the host has a recent version of smartmontools
  installed, as the OSDs cannot reach it.

* ``ceph device get-health-metrics`` has no SMART data to report.

* Disk life expectancy predictions are not available, and the
  ``CephDeviceFailurePredicted`` family of alerts from the default alert rules in
  :ref:`enable-alerts` does not fire, as both rely on these metrics.

Monitor disk health on each host with smartmontools, as described below,
rather than relying on Ceph for it.

Since the OSDs cannot collect the metrics, you can turn off the periodic health
scrape that Ceph runs for every device:

.. code-block:: none

   sudo ceph device monitoring off

To turn it back on, run ``sudo ceph device monitoring on``.

Check disk health from the host
-------------------------------

Install smartmontools on the host:

.. code-block:: none

   sudo apt install smartmontools

List the disks MicroCeph uses for OSDs. The ``Disks configured in MicroCeph``
table shows the OSD ID, the cluster member and the path of each disk:

.. code-block:: none

   sudo microceph disk list

On the host listed under ``LOCATION``, query the disk at the listed path:

.. code-block:: none

   sudo smartctl -x <path>

For a quick pass or fail verdict, use ``sudo smartctl -H <path>`` instead.

Disks behind a hardware RAID controller often do not expose SMART data
directly. For those, ``smartctl`` needs a controller-specific ``-d`` option,
such as ``-d megaraid,N``, or the controller vendor's own tools. See the
``smartctl`` manual page for the supported device types.

To be warned about failing disks, run the ``smartd`` daemon that comes with
smartmontools on each host, or collect SMART metrics with your existing host
monitoring.
