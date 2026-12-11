.. meta::
   :description: Configure LDAP authentication for S3 users on the MicroCeph Tentacle gateway and verify a directory login.

.. _configure-rgw-ldap:

Configure LDAP authentication for S3
====================================

Configure the Ceph Object Gateway (RGW) in MicroCeph Tentacle to check S3 users'
credentials against an LDAP directory. This setup changes S3 authentication
only. See :ref:`rgw-s3-authentication` for the available authentication and
role options.

Before you begin
----------------

- :ref:`Enable RGW with an HTTPS endpoint <enable-service-instances>`.
- Make sure RGW can connect to the LDAP server over TLS (LDAPS) and verify its
  certificate on every machine that runs RGW.
- Create a directory service account that can search for user entries. RGW uses
  this account, called the *bind account*, to look up users before checking
  their passwords.
- Check that directory usernames do not match existing local RGW usernames.
  RGW treats matching usernames as the same user.

Configure RGW
-------------

On each machine that runs RGW, put the bind account password in a root-owned
file with mode ``0600``. This example uses
``/var/snap/microceph/common/rgw-ldap-secret``. Use the same path on every RGW
machine. ``rgw_ldap_secret`` takes the file path, not the password.

Run the following commands once, from a MicroCeph cluster member. They set
options for the gateway service (``client.radosgw.gateway``) in the cluster
configuration. Replace the URL and the bind account's distinguished name (DN)
with your own values. The search base DN tells RGW where in the directory to
look for users. ``uid`` is the username attribute in this example; replace it
if your directory uses a different attribute.

.. code-block:: shell

   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_uri ldaps://ldap.example.com:636
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_binddn 'cn=rgw,ou=services,dc=example,dc=com'
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_secret /var/snap/microceph/common/rgw-ldap-secret
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_searchdn 'ou=users,dc=example,dc=com'
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_dnattr uid
   sudo microceph.ceph config set client.radosgw.gateway rgw_s3_auth_use_ldap true

On each RGW host, restart the service. If you have multiple RGW instances,
restart them one at a time and check that each is serving requests before
moving to the next.

.. code-block:: shell

   sudo snap restart microceph.rgw

Verify S3 access
----------------

.. warning::

   The LDAP token contains the user's password. Base64 encoding does not
   encrypt it. Send it only over HTTPS and keep it out of logs and shell
   history.

#. Generate a token for a test user using
   `Ceph's LDAP authentication guide`_. In an S3 client that accepts LDAP
   tokens, use the token as the access key ID and leave the secret access key
   empty. Point the client at your RGW HTTPS endpoint.
#. List buckets and check that the response identifies the directory user as
   the owner, not ``anonymous``. The bucket list can be empty for a new user.
#. Generate another token for the same user with an incorrect password and
   repeat the request. RGW should reject it; an empty bucket list is not a
   rejection.

If the valid token fails, check that the bind account can find the test user
with the configured search base and username attribute. Run that check from
an RGW host to rule out basic network or directory configuration problems.

.. _Ceph's LDAP authentication guide: https://docs.ceph.com/en/tentacle/radosgw/ldap-auth/
