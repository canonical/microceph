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

- :ref:`Enable RGW with an HTTPS endpoint <enable-rgw-https>`.
- Make sure RGW can connect to the LDAP server over TLS (LDAPS) and verify its
  certificate on every RGW host. If the LDAP server uses a private CA, add
  its certificate to the trust store on each host. See
  `Install a root CA certificate in the trust store`_.
  On each RGW host, create ``/var/snap/microceph/current/ldaprc`` if it is
  missing. In that file, set
  ``TLS_CACERT /etc/ssl/certs/ca-certificates.crt`` and ``TLS_REQCERT demand``
  so the RGW service uses the host CA bundle and verifies the server certificate.
  OpenLDAP looks for ``ldaprc`` in the RGW service's working directory. The
  snap runs RGW in ``SNAP_DATA``, the revision-specific directory that
  ``current`` points to. Snapd copies this file to the new revision during
  a refresh. After refreshing MicroCeph, confirm that both settings are
  still present at that path on each RGW host. See `Snap revision data`_.
- Create a directory service account that can search for user entries. RGW uses
  this account, called the *bind account*, to look up users before checking
  their passwords.
- List the existing RGW user IDs with ``sudo microceph.radosgw-admin user list``.
  Check for IDs that match LDAP usernames in the search scope.
  RGW treats a matching directory user as the existing RGW user,
  giving them access to that user's buckets and objects. Resolve any naming
  conflicts or restrict the LDAP search scope before enabling LDAP
  authentication.

Configure RGW
-------------

Before setting the cluster-wide LDAP options, create the bind password file
at the same path on every machine that runs RGW. Confirm that the snap data
directory ``/var/snap/microceph/common`` exists on each host. Run this example
in a root Bash shell on each RGW host. It prompts for the password without
echoing it and writes it to a root-owned file with mode ``0600``. The snap
runs the RGW service as root, which can read this file.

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

Run the following commands once in a root Bash shell on a MicroCeph cluster
member. They set options for the gateway service (``client.radosgw.gateway``)
in the cluster configuration. Replace the URL and the bind account's
distinguished name (DN) with your own values. The search base DN tells RGW
where in the directory to look for users. Replace ``uid`` if your directory
uses a different username attribute. Set ``rgw_ldap_secret`` to the path of
the file you created.

.. code-block:: shell

   microceph.ceph config set client.radosgw.gateway rgw_ldap_uri ldaps://ldap.example.com:636
   microceph.ceph config set client.radosgw.gateway rgw_ldap_binddn 'cn=rgw,ou=services,dc=example,dc=com'
   microceph.ceph config set client.radosgw.gateway rgw_ldap_secret /var/snap/microceph/common/rgw-ldap-secret
   microceph.ceph config set client.radosgw.gateway rgw_ldap_searchdn 'ou=users,dc=example,dc=com'
   microceph.ceph config set client.radosgw.gateway rgw_ldap_dnattr uid
   microceph.ceph config set client.radosgw.gateway rgw_s3_auth_use_ldap true

Before restarting, verify that the file at the configured path is owned by
root and has mode ``0600`` on every RGW host. Restart the RGW instances one at
a time and check that each is serving requests before moving to the next.

.. code-block:: shell

   sudo snap restart microceph.rgw

During the rolling restart, gateways still using the old configuration may
reject LDAP tokens. After each gateway restarts, verify LDAP authentication
with a valid token as described below.

Verify S3 access
----------------

.. warning::

   The LDAP token contains the user's password. Base64 encoding does not
   encrypt it. Send it only over HTTPS and keep it out of logs and shell
   history. Keep Boto3 debug logging disabled because it can log the access
   key ID, which contains the token.

#. Generate a token for a test user using `Ceph's LDAP authentication guide`_.
#. In a terminal with Boto3 installed, run the following command. If you
   need to install Boto3, activate a Python virtual environment and run
   ``python3 -m pip install boto3``. Replace the endpoint URL with your RGW HTTPS
   endpoint and enter the token at the prompt. Boto3 uses the token as the
   access key ID with an empty secret access key.

   .. code-block:: bash

      python3 - <<'PY'
      from getpass import getpass

      import boto3
      from botocore.config import Config
      from botocore.exceptions import ClientError

      s3 = boto3.client(
          "s3",
          endpoint_url="https://rgw.example.com",
          region_name="us-east-1",
          aws_access_key_id=getpass("LDAP token: "),
          aws_secret_access_key="",
          config=Config(signature_version="s3v4"),
      )
      try:
          print(s3.list_buckets()["Owner"]["ID"])
      except ClientError as error:
          raise SystemExit(error.response["Error"]["Code"]) from None
      PY

   Check that the printed owner ID matches the directory username. The bucket
   list can be empty for a new user.
#. Generate another token for the same user with an incorrect password and
   repeat the request. The command should exit with an S3 error code.

On any RGW host where the valid token fails, check that the bind password
file exists at the configured path and that RGW can read it. From that host,
check that the bind account can find the test user with the configured search
base and username attribute.

.. _Ceph's LDAP authentication guide: https://docs.ceph.com/en/tentacle/radosgw/ldap-auth/
.. _Install a root CA certificate in the trust store: https://ubuntu.com/server/docs/how-to/security/install-a-root-ca-certificate-in-the-trust-store/
.. _Snap revision data: https://snapcraft.io/docs/explanation/how-snaps-work/revisions/#data-management
