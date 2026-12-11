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

Before setting the cluster-wide LDAP options, create the bind password file
at the same path on every machine that runs RGW. Run this example in a root
Bash shell on each RGW host. It prompts for the password without echoing it
and writes it to a root-owned file with mode ``0600``.

.. code-block:: bash

   (
       set +x
       umask 077
       IFS= read -rs -p 'LDAP bind password: ' bind_password || exit 1
       printf '\n'
       secret_file=/var/snap/microceph/common/rgw-ldap-secret
       tmp_file=$(mktemp "$secret_file.XXXXXX.tmp") || exit 1
       trap 'rm -f -- "$tmp_file"' EXIT
       printf '%s' "$bind_password" > "$tmp_file" &&
           mv -fT -- "$tmp_file" "$secret_file"
   )

Run the following commands once, from a MicroCeph cluster member. They set
options for the gateway service (``client.radosgw.gateway``) in the cluster
configuration. Replace the URL and the bind account's distinguished name (DN)
with your own values. The search base DN tells RGW where in the directory to
look for users. Replace ``uid`` if your directory uses a different username
attribute. Set ``rgw_ldap_secret`` to the path of the file you created.

.. code-block:: shell

   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_uri ldaps://ldap.example.com:636
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_binddn 'cn=rgw,ou=services,dc=example,dc=com'
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_secret /var/snap/microceph/common/rgw-ldap-secret
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_searchdn 'ou=users,dc=example,dc=com'
   sudo microceph.ceph config set client.radosgw.gateway rgw_ldap_dnattr uid
   sudo microceph.ceph config set client.radosgw.gateway rgw_s3_auth_use_ldap true

Before restarting, verify that the file at the configured path is owned by
root and has mode ``0600`` on every RGW host. Restart the RGW instances one at
a time and check that each is serving requests before moving to the next.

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

On any RGW host where the valid token fails, check that the bind password
file exists at the configured path and that RGW can read it. From that host,
check that the bind account can find the test user with the configured search
base and username attribute.

.. _Ceph's LDAP authentication guide: https://docs.ceph.com/en/tentacle/radosgw/ldap-auth/
