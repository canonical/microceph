.. meta::
   :description: How to visualise the metrics of your MicroCeph cluster in Grafana with the upstream Ceph dashboards.

.. _enable-grafana-dashboards:

Visualise metrics with Grafana dashboards
=========================================

Grafana turns the metrics that Prometheus collects from your MicroCeph cluster into dashboards. Upstream Ceph maintains a set of ready-made Grafana dashboards that cover the cluster, its OSDs, pools and hosts, and the CephFS, RBD and RGW services. This guide shows how to load those dashboards into Grafana for a MicroCeph cluster.

Prerequisites
-------------

* Metrics collection with Prometheus is enabled for your MicroCeph cluster. Follow the :ref:`guide on enabling metrics collection with Prometheus <enable-metrics>` if you haven't configured it.
* A running Grafana instance that can reach the Prometheus server. See the `Grafana installation documentation <https://grafana.com/docs/grafana/latest/setup-grafana/installation/>`_.

Label the MicroCeph scrape job
------------------------------

The upstream dashboards have a ``cluster`` selector that is filled from the ``cluster`` label of the Ceph series, so that one Grafana instance can show several clusters. The Ceph Manager Prometheus module does not set this label, so add it to the targets of the scrape job. The cluster FSID makes a good value because it is unique to each cluster. Print it on any MicroCeph node:

.. code-block:: none

   sudo ceph fsid

Then add the label, together with the ``honor_labels`` setting that the :external+upstream-ceph:doc:`Ceph Prometheus module <mgr/prometheus>` documentation recommends, to the scrape job you configured for MicroCeph:

.. code-block:: yaml

    # microceph.yaml
    global:
        external_labels:
            monitor: 'microceph'

    # Scrape Job
    scrape_configs:
      - job_name: 'microceph'

        # Ceph's default for scrape_interval is 15s.
        scrape_interval: 15s

        # Keep the labels that the Prometheus module sets on its series.
        honor_labels: true

        # List of all the ceph-mgr instances along with default (or configured) port.
        static_configs:
        - targets: ['10.245.165.103:9283', '10.245.165.205:9283', '10.245.165.94:9283']
          labels:
            # Output of 'sudo ceph fsid'.
            cluster: '90457806-a798-47f2-aca1-a8a93739941a'

Restart Prometheus, or send it a ``SIGHUP``, so that it reloads the configuration file.

Add Prometheus as a Grafana data source
---------------------------------------

In Grafana, open **Connections** > **Data sources**, select **Add data source** and choose **Prometheus**. Set the server URL to the address of your Prometheus server, for example ``http://<prometheus_addr>:9090``, then select **Save & test**.

For details, see the `Grafana documentation on the Prometheus data source <https://grafana.com/docs/grafana/latest/datasources/prometheus/>`_.

Import the Ceph dashboards
--------------------------

The dashboards are JSON files in the ``monitoring/ceph-mixin/dashboards_out`` directory of the `Ceph repository <https://github.com/ceph/ceph>`_. Each Ceph release has its own branch, so take the files from the branch that matches the Ceph release in your MicroCeph snap, for example ``squid`` for the ``squid/stable`` channel. The ``Tracking`` column of ``snap list microceph`` shows the channel that a node follows.

Download the dashboards you need, for example:

.. code-block:: none

   for dashboard in ceph-cluster osds-overview pool-overview; do
       curl -fsSLO "https://raw.githubusercontent.com/ceph/ceph/squid/monitoring/ceph-mixin/dashboards_out/${dashboard}.json"
   done

The most commonly used dashboards are:

.. list-table::
   :header-rows: 1

   * - File
     - Dashboard
   * - ``ceph-cluster.json``
     - Cluster health, capacity, placement groups and client I/O
   * - ``ceph-cluster-advanced.json``
     - Detailed cluster view, including active alerts
   * - ``osds-overview.json``
     - OSD latency, sizes and placement group distribution
   * - ``pool-overview.json``
     - Per-pool capacity, compression and client I/O
   * - ``cephfs-overview.json``
     - CephFS metadata server workload
   * - ``rbd-overview.json``
     - Per-image RBD I/O and latency
   * - ``radosgw-overview.json``
     - RGW request rates, latency and bandwidth

In Grafana, open **Dashboards**, select **New** > **Import**, upload one of the JSON files and select **Import**. Repeat this for each file. Once a dashboard is open, pick your Prometheus data source and your cluster in the selectors at the top of the page.

Panels without data
-------------------

Several panels, such as the OSD latency, MDS workload and RGW panels, plot the performance counters of individual Ceph daemons. Since the Reef release, the Prometheus module leaves those counters to the ``ceph-exporter`` daemon, which MicroCeph does not deploy, so those panels stay empty by default. To have the Prometheus module export the counters itself, run:

.. code-block:: none

   sudo ceph config set mgr mgr/prometheus/exclude_perf_counters false

Gathering the counters of every daemon adds load to the active ceph-mgr instance, which can be noticeable on large clusters.

The RBD dashboards plot per-image statistics, which the Prometheus module only collects for the pools listed in its ``rbd_stats_pools`` option. For example, to collect them for the ``block_pool`` pool:

.. code-block:: none

   sudo ceph config set mgr mgr/prometheus/rbd_stats_pools "block_pool"

The host dashboards, ``hosts-overview.json`` and ``host-details.json``, also need the host metrics of the `Prometheus node exporter <https://github.com/prometheus/node_exporter>`_, which MicroCeph does not deploy either.
