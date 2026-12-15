*** Settings ***
Documentation    auth-rotation-tests (multi-node)
...    Verifies CephX key rotation of the shared RGW gateway credential in a
...    multi-member cluster: an activation failure after the commit does not
...    strand the failed member on the revoked credential; a staging failure
...    before the commit stops safely, with first-use promotion of the staged
...    pending key as the documented caveat. Both cases recover by re-running
...    the rotation, verified with fresh S3 reads through each gateway's own
...    endpoint.
Resource        ../resources/microceph_harness.resource
Suite Setup     Auth Rotation Multinode Suite Setup
Suite Teardown  Teardown MicroCeph Environment
Test Tags       multi-node    auth    rotation    rgw    lxd    slow    integration

*** Keywords ***
Auth Rotation Multinode Suite Setup
    [Documentation]    Three-node cluster with an OSD and an RGW gateway on each
    ...    node, so the shared client.radosgw.gateway credential has one consumer
    ...    per member. An S3 fixture (test user with fixed keys, one bucket, one
    ...    object) backs fresh reads through each gateway's own endpoint; the
    ...    credentials follow the harness' existing test convention and are not
    ...    secrets.
    Provision Multinode VM    microceph-auth-rotation-mn-vm    ${OUTER_VM_DISK}    public
    Bootstrap Head Node    public
    Join Worker Nodes To Cluster    public
    Add OSD To Node    node-wrk0
    Add OSD To Node    node-wrk1
    Add OSD To Node    node-wrk2
    Wait For OSD Count Head    3
    Enable RGW On Node    node-wrk0
    Enable RGW On Node    node-wrk1
    Enable RGW On Node    node-wrk2
    Wait For RGW On Head Node    3
    Run In Container    node-wrk0    microceph.radosgw-admin user create --uid=test --display-name=test    60
    Run In Container    node-wrk0    microceph.radosgw-admin key create --uid=test --key-type=s3 --access-key fooAccessKey --secret-key fooSecretKey    30
    Run In Container    node-wrk0    echo rotation-fresh-read > /root/seed.txt    10
    Run In Container    node-wrk0    s3cmd --host localhost --host-bucket=localhost/%\\(bucket\\) --access_key=fooAccessKey --secret_key=fooSecretKey --no-ssl mb s3://rotationbucket    30
    Run In Container    node-wrk0    s3cmd --host localhost --host-bucket=localhost/%\\(bucket\\) --access_key=fooAccessKey --secret_key=fooSecretKey --no-ssl put /root/seed.txt s3://rotationbucket    30

Enable RGW On Node
    [Documentation]    Enables the RGW daemon on the specified inner container.
    [Arguments]    ${container}
    Run In Container    ${container}    microceph enable rgw    120

Get Container IPv4
    [Documentation]    Returns the first IPv4 address (eth0) of an inner container.
    [Arguments]    ${container}
    ${res}=    Run In Container And Check    ${container}    hostname -I | cut -d' ' -f1    30
    RETURN    ${res.stdout.strip()}

Read Object Through Gateway
    [Documentation]    Fresh S3 GET of the seeded object against one specific
    ...    member's gateway endpoint, issued from node-wrk2 (unchecked: the
    ...    caller asserts on rc).
    [Arguments]    ${gateway_ip}
    ${res}=    Run In Container Unchecked    node-wrk2    s3cmd --host ${gateway_ip} --host-bucket=${gateway_ip}/%\\(bucket\\) --access_key=fooAccessKey --secret_key=fooSecretKey --no-ssl get s3://rotationbucket/seed.txt /tmp/fresh-read.txt    60
    RETURN    ${res}

Gateway Read Succeeds
    [Documentation]    Pollable predicate: a fresh read through this gateway works.
    [Arguments]    ${gateway_ip}
    ${res}=    Read Object Through Gateway    ${gateway_ip}
    Should Be Equal As Integers    ${res.rc}    0

Gateway Read Fails
    [Documentation]    Pollable predicate: a fresh read through this gateway fails.
    [Arguments]    ${gateway_ip}
    ${res}=    Read Object Through Gateway    ${gateway_ip}
    Should Not Be Equal As Integers    ${res.rc}    0

Gateway Key Promoted
    [Documentation]    Pollable predicate: the gateway's active key changed
    ...    (a staged consumer's first authentication promoted the pending key).
    [Arguments]    ${old_key}
    ${key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True
    Should Not Be Equal    ${key.stdout.strip()}    ${old_key}

*** Test Cases ***
Test Gateway Rotation Later Member Failure And Recovery
    [Documentation]    Disables the gateway service on a non-coordinator member,
    ...    rotates the shared credential (the commit retires the old key while the
    ...    disabled member cannot reload), verifies the failed member holds the
    ...    committed key on disk rather than the revoked one, then recovers and
    ...    confirms fresh authentication from that member.
    [Tags]    auth    rotate    rgw    multi-node    recovery
    # The gateway credential before the rotation, for comparison.
    ${old_key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True

    # Simulate the later member being unable to activate the rotated
    # credential: partition its Ceph (public) network. The microcluster API
    # lives on eth0, so the member endpoint stays reachable and staging
    # (writing the keyring files) succeeds; the commit retires the old key;
    # but the activation on node-wrk2 can never confirm credential uptake —
    # its rgw cannot reach the monitors on eth1 — and the run pauses blocked.
    # (Service-level injections do NOT work: snapd's restart revives a
    # 'snap stop --disable'd service, and neither a persistent nor a runtime
    # 'systemctl mask' stops snapd's own restart path.) The partition also
    # isolates node-wrk2's mon and OSD; quorum and the rotation carry on via
    # the other members, and both recover when the rule is removed.
    Exec In Container    node-wrk2    iptables -A OUTPUT -o eth1 -j DROP    timeout=60    check=True

    # Rotate the shared gateway credential: the commit retires the old key,
    # then activation fails on node-wrk2 — the run pauses blocked (exit 3).
    ${rotate_res}=    Run In Container Unchecked    node-wrk0    microceph auth rotate --client client.radosgw.gateway    300
    Should Be Equal As Integers    ${rotate_res.rc}    3
    Should Contain    ${rotate_res.stdout}    Rotation paused
    ${status_res}=    Run In Container And Check    node-wrk0    microceph auth status    30
    Should Contain    ${status_res.stdout}    State: blocked

    # Regression: staging completes for EVERY consumer before any activation,
    # so node-wrk2's keyring on disk already carries the committed key — it is
    # not left holding the revoked old one.
    ${committed_key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True
    Should Not Be Equal    ${committed_key.stdout.strip()}    ${old_key.stdout.strip()}
    ${staged_keyring}=    Run In Container And Check    node-wrk2    cat /var/snap/microceph/current/conf/ceph.client.radosgw.gateway.keyring    30
    Should Contain    ${staged_keyring.stdout}    ${committed_key.stdout.strip()}
    Should Not Contain    ${staged_keyring.stdout}    ${old_key.stdout.strip()}

    # Recover: lift the network partition and re-run the rotation to
    # completion.
    Exec In Container    node-wrk2    iptables -D OUTPUT -o eth1 -j DROP    timeout=60    check=True
    ${resume_res}=    Run In Container Unchecked    node-wrk0    microceph auth rotate --client client.radosgw.gateway    300
    Should Be Equal As Integers    ${resume_res.rc}    0
    Should Contain    ${resume_res.stdout}    Successfully rotated key for client.radosgw.gateway
    Wait For RGW On Head Node    3

    # Fresh authentication with the rotated credential from the non-coordinator
    # member itself: a new client session using only the on-disk keyring.
    ${fresh_auth}=    Run In Container Unchecked    node-wrk2    microceph.ceph --name client.radosgw.gateway --keyring /var/snap/microceph/current/conf/ceph.client.radosgw.gateway.keyring auth get client.radosgw.gateway    60
    Should Be Equal As Integers    ${fresh_auth.rc}    0

Test Gateway Staging Failure Promotion And Recovery
    [Documentation]    Breaks the coordinator's local keyring write after the
    ...    remote gateways acknowledged staging, so the rotation stops with the
    ...    pending key uncommitted in the auth database. An independent restart
    ...    of a staged gateway promotes that key (first-use promotion): the
    ...    staged gateway keeps serving, while the unstaged coordinator loses
    ...    fresh reads after its own restart — the documented limitation of a
    ...    staging failure. Repairing the write failure and re-running the
    ...    rotation restores fresh reads through BOTH gateways.
    [Tags]    auth    rotate    rgw    multi-node    staging    recovery
    ${old_key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True
    ${wrk0_ip}=    Get Container IPv4    node-wrk0
    ${wrk1_ip}=    Get Container IPv4    node-wrk1

    # Baseline: both gateways serve a fresh read with the current key.
    ${read0}=    Read Object Through Gateway    ${wrk0_ip}
    Should Be Equal As Integers    ${read0.rc}    0
    ${read1}=    Read Object Through Gateway    ${wrk1_ip}
    Should Be Equal As Integers    ${read1.rc}    0

    # Arm the fault: the coordinator's local keyring write fails. Remote
    # members stage first (the fan-out order), so the remote gateways hold
    # the pending key when the run stops.
    Exec In Container    node-wrk0    chmod    a-w    /var/snap/microceph/current/data/radosgw/ceph-radosgw.gateway    timeout=30    check=True
    ${rotate_res}=    Run In Container Unchecked    node-wrk0    microceph auth rotate --client client.radosgw.gateway    300
    Should Be Equal As Integers    ${rotate_res.rc}    1
    Should Contain    ${rotate_res.stdout}    auth rotation failed
    ${status_res}=    Run In Container And Check    node-wrk0    microceph auth status    30
    Should Contain    ${status_res.stdout}    State: failed

    # Nothing was committed: the active key is still the old one — until a
    # staged consumer independently re-authenticates.
    ${mid_key}=    Exec In Container    node-wrk0    microceph.ceph    auth    get-key    client.radosgw.gateway    timeout=30    check=True
    Should Be Equal    ${mid_key.stdout.strip()}    ${old_key.stdout.strip()}

    # Restart the STAGED gateway: it loads the staged keyring (pending key as
    # active) and its first authentication promotes the pending key, retiring
    # the old one.
    Exec In Container    node-wrk1    snap    restart    microceph.rgw    timeout=120    check=True
    Wait Until Keyword Succeeds    60s    3s    Gateway Key Promoted    ${old_key.stdout.strip()}

    # The staged (promoted) gateway serves fresh reads with the new key...
    ${read1}=    Read Object Through Gateway    ${wrk1_ip}
    Should Be Equal As Integers    ${read1.rc}    0

    # ...but the UNSTAGED coordinator, after its own restart, can no longer
    # authenticate with the retired key: fresh reads through it fail (the
    # documented limitation).
    Exec In Container    node-wrk0    snap    restart    microceph.rgw    timeout=120    check=True
    Wait Until Keyword Succeeds    90s    5s    Gateway Read Fails    ${wrk0_ip}

    # Repair the write fault and re-run: the rotation restages, commits and
    # reloads every gateway; fresh reads succeed through BOTH gateways.
    Exec In Container    node-wrk0    chmod    u+w    /var/snap/microceph/current/data/radosgw/ceph-radosgw.gateway    timeout=30    check=True
    ${resume_res}=    Run In Container Unchecked    node-wrk0    microceph auth rotate --client client.radosgw.gateway    300
    Should Be Equal As Integers    ${resume_res.rc}    0
    Should Contain    ${resume_res.stdout}    Successfully rotated key for client.radosgw.gateway
    Wait For RGW On Head Node    3
    Wait Until Keyword Succeeds    90s    5s    Gateway Read Succeeds    ${wrk0_ip}
    ${read1}=    Read Object Through Gateway    ${wrk1_ip}
    Should Be Equal As Integers    ${read1.rc}    0
