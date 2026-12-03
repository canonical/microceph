*** Settings ***
Documentation    auth-rotation-tests (multi-node)
...    Verifies CephX key rotation of the shared RGW gateway credential in a
...    multi-member cluster: when a later member fails to activate the rotated
...    key after an earlier consumer already uses it, the failed member is not
...    stranded on the revoked credential, and after recovery the rotation
...    completes and the member freshly authenticates with the new key.
Resource        ../resources/microceph_harness.resource
Suite Setup     Auth Rotation Multinode Suite Setup
Suite Teardown  Teardown MicroCeph Environment
Test Tags       multi-node    auth    rotation    rgw    lxd    slow    integration

*** Keywords ***
Auth Rotation Multinode Suite Setup
    [Documentation]    Three-node cluster with an OSD and an RGW gateway on each
    ...    node, so the shared client.radosgw.gateway credential has one consumer
    ...    per member.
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

Enable RGW On Node
    [Documentation]    Enables the RGW daemon on the specified inner container.
    [Arguments]    ${container}
    Run In Container    ${container}    microceph enable rgw    120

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
