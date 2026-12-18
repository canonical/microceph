.. meta::
   :description: MicroCeph reference information, including CLI commands, the cluster database and release notes.

.. _snap-reference:

Reference
=========

Our Reference section provides technical details about MicroCeph, such
as reference information about the command line interface and notes on
major MicroCeph releases.


CLI Commands
------------

MicroCeph has a command line interface that can be used to manage a client and the cluster, as well as query the status of any current deployment.
Each command is documented separately, or use the help argument from the command line to learn more about the commands while working with MicroCeph,
with ``microceph help``.

.. toctree::
   :maxdepth: 1

   commands/index


Cluster database
----------------

The cluster database section explains how to inspect the database that
MicroCeph keeps its cluster state in, and what each of its tables holds.

.. toctree::
   :maxdepth: 1

   cluster-database


Release Notes
-------------

The release notes section provides details on major MicroCeph releases.

.. toctree::
   :maxdepth: 1

   release-notes

.. _ref-arch-reference-section:

Canonical Ceph hardware recommendations
-----------------------------------------

Our hardware recommendations section contains hardware specification
recommendations for Canonical Ceph clusters, basing these specifications on
cluster service placement strategy. It also includes recommendations for
infrastructure node requirements depending on the method of deployment, i.e.
via charms or snap.

.. toctree::
   :maxdepth: 1

   Canonical Ceph hardware recommendations <canonical-ceph-hardware-recommendations/index>