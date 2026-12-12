*** Settings ***
Documentation    Verify kernel RBD mapping through the strictly confined snap.
Resource        ../resources/microceph_harness.resource
Suite Setup     Set Up RBD Cluster
Suite Teardown  Teardown MicroCeph Environment
Test Tags       single-node    rbd    lxd    integration

*** Variables ***
# The kernel RBD client must support the cluster's default AES-256 CephX keys.
${OUTER_VM_IMAGE}    ubuntu:26.04

*** Keywords ***
Set Up RBD Cluster
    Launch Outer Test VM    vm_name=microceph-rbd-mapping-vm
    Copy Snap To VM
    Install And Bootstrap MicroCeph
    Run In VM And Check    sudo microceph disk add loop,1G,3    120
    Wait For OSD Count Up In    3

*** Test Cases ***
Test Map And Unmap RBD Image
    [Documentation]    Maps an image through the confined snap and checks the host block device lifecycle.
    Run In VM And Check    sudo snap connect microceph:dm-crypt    30
    Run In VM And Check    sudo microceph.ceph osd pool create map-test 8    30
    Run In VM And Check    sudo microceph.rbd pool init map-test    30
    Run In VM And Check    sudo microceph.rbd create --size 24M map-test/image    30
    ${mapped}=    Run In VM And Check    sudo microceph.rbd map map-test/image    30
    ${device}=    Strip String    ${mapped.stdout}
    Should Match Regexp    ${device}    ^/dev/rbd[0-9]+$
    Run In VM And Check    test -b ${device}    10
    Run In VM And Check    sudo microceph.rbd unmap ${device}    30
    Run In VM And Check    test ! -b ${device}    10
    Run In VM And Check    sudo microceph.rbd rm map-test/image    30
