.. meta::
   :description: Enable STS on the MicroCeph Tentacle gateway and verify temporary S3 credentials for an IAM role.

.. _configure-rgw-sts:

Configure STS for temporary S3 access
=====================================

Enable Security Token Service (STS) in the Ceph Object Gateway (RGW) on
MicroCeph Tentacle. STS lets a user or application take on an IAM role and
receive short-lived S3 credentials for that role. Use ``AssumeRole`` if the
caller already has S3 credentials, or ``AssumeRoleWithWebIdentity`` if the
caller has a token from an OpenID Connect (OIDC) provider. See
:ref:`rgw-s3-authentication` for the supported flows.

Before you begin
----------------

- :ref:`Enable RGW with an HTTPS endpoint <enable-service-instances>`.
- Use an RGW account that can create IAM roles and attach policies to them.
  If you use web identity, you also need permission to register an OIDC
  provider in RGW.
- If you use web identity, check that RGW can reach the provider's HTTPS
  discovery document and signing keys. The discovery document tells RGW
  where to find the keys it uses to verify tokens.

Enable STS
----------

Generate a key with ``ceph-authtool --gen-print-key`` on a trusted machine
with the Ceph utilities installed. The key encrypts and decrypts STS session
tokens. All RGW instances in the same zone must use the same key. In a
multisite deployment, use the same key in every zone in the realm.

Run the following commands once, in a root Bash shell on a trusted MicroCeph
cluster member. When prompted, enter the generated key. The prompt does not
show the key or record it in shell history, but the key is passed to the Ceph
command and stored in the cluster configuration. Do not share configuration
output that includes the key.

.. code-block:: bash

   read -rs -p 'STS key: ' sts_key
   microceph.ceph config set client.radosgw.gateway rgw_sts_key "$sts_key"
   unset sts_key
   microceph.ceph config set client.radosgw.gateway rgw_s3_auth_use_sts true

On each RGW host, restart the service. If you have multiple RGW instances,
restart them one at a time and check that each is serving requests before
moving to the next.

.. code-block:: shell

   sudo snap restart microceph.rgw

Create a role and request credentials
-------------------------------------

Follow `Ceph's STS examples`_ for the API calls. Point your IAM, STS and S3
clients at your RGW HTTPS endpoint, not at AWS.

#. Create the role with a *trust policy* that says who can assume it:

   - For ``AssumeRole``, allow the intended S3 identity to call
     ``sts:AssumeRole``.
   - For ``AssumeRoleWithWebIdentity``, first register the OIDC provider in RGW
     with its issuer URL, client ID and thumbprint. Allow that provider to use
     ``sts:AssumeRoleWithWebIdentity``, and restrict which identities can
     assume the role using token claims such as ``sub`` (the subject ID).

#. Attach a *permissions policy* that says what the temporary credentials can
   do. For a test, create two objects in a private bucket and grant
   ``s3:GetObject`` for only one of them.
#. Request credentials for the role. Pass the role identifier (ARN) returned
   when you created it. For ``AssumeRole``, sign the request with the allowed
   identity's S3 credentials. For ``AssumeRoleWithWebIdentity``, pass a token
   issued for the registered OIDC client. The web identity request does not
   require an existing S3 access key.

Verify S3 access
----------------

Configure your S3 client with all three values returned by STS: the temporary
access key ID, secret access key and session token. If you use environment
variables, these are ``AWS_ACCESS_KEY_ID``, ``AWS_SECRET_ACCESS_KEY`` and
``AWS_SESSION_TOKEN``. Make sure the client uses these values rather than your
usual S3 credentials.

With the test policy above, download each object in turn. The permitted object
should download successfully. For the other object, RGW should return
``AccessDenied``. Then try to assume the role with an S3 identity or OIDC
subject that the trust policy does not allow. RGW should reject the request
without issuing credentials.

.. _Ceph's STS examples: https://docs.ceph.com/en/tentacle/radosgw/STS/#examples
