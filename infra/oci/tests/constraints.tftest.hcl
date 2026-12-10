# Credential-free plan constraints for the single-host stack.
# All OCIDs, keys, and names below are synthetic fixtures for the mock
# provider only; they are not account values and must never be applied.

mock_provider "oci" {}

# Computed IDs are unknown during a plan, so each resource gets a
# synthetic plan-time ID. Assertions still compare the declared
# wiring; only the identity values are fixed.
override_resource {
  target          = oci_core_vcn.server
  override_during = plan
  values = {
    id = "ocid1.vcn.oc1..syntheticvcn"
  }
}

override_resource {
  target          = oci_core_internet_gateway.server
  override_during = plan
  values = {
    id = "ocid1.internetgateway.oc1..syntheticigw"
  }
}

override_resource {
  target          = oci_core_route_table.server
  override_during = plan
  values = {
    id = "ocid1.routetable.oc1..syntheticroutetable"
  }
}

override_resource {
  target          = oci_core_security_list.server
  override_during = plan
  values = {
    id = "ocid1.securitylist.oc1..syntheticsecuritylist"
  }
}

override_resource {
  target          = oci_core_subnet.server
  override_during = plan
  values = {
    id = "ocid1.subnet.oc1..syntheticsubnet"
  }
}

override_resource {
  target          = oci_core_instance.server
  override_during = plan
  values = {
    id = "ocid1.instance.oc1..syntheticinstance"
  }
}

override_resource {
  target          = oci_core_volume.data
  override_during = plan
  values = {
    id = "ocid1.volume.oc1..syntheticvolume"
  }
}

variables {
  tenancy_ocid             = "ocid1.tenancy.oc1..aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
  compartment_ocid         = "ocid1.compartment.oc1..bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
  home_region              = "eu-frankfurt-1"
  object_storage_namespace = "syntheticnamespace"
  backup_bucket_name       = "synthetic-backups"
  backup_group_ocid        = "ocid1.group.oc1..cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
  availability_domain      = "syntheticAD1"
  image_ocid               = "ocid1.image.oc1..dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
  ssh_authorized_key       = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINEN1gybaLJvaz7HVw72PSHZF68jr1qmEIn2Eimker8e operator@example.invalid"
  ssh_allowed_cidrs        = ["203.0.113.10/32"]
  public_enabled           = false
  public_hostname          = null
}

run "restricted_by_default" {
  command = plan

  variables {
    public_enabled  = false
    public_hostname = null
  }

  assert {
    condition     = oci_core_instance.server.shape == "VM.Standard.A1.Flex"
    error_message = "instance shape must stay VM.Standard.A1.Flex"
  }

  assert {
    condition     = oci_core_instance.server.shape_config[0].ocpus == 1 && oci_core_instance.server.shape_config[0].memory_in_gbs == 6
    error_message = "instance must be fixed at 1 OCPU and 6 GB"
  }

  assert {
    condition     = oci_core_instance.server.source_details[0].source_type == "image" && oci_core_instance.server.source_details[0].source_id == var.image_ocid
    error_message = "boot volume must use the supplied image OCID"
  }

  assert {
    condition     = oci_core_instance.server.source_details[0].boot_volume_size_in_gbs == "50" && oci_core_instance.server.source_details[0].boot_volume_vpus_per_gb == "10"
    error_message = "boot volume must be 50 GB at 10 VPUs per GB"
  }

  assert {
    condition     = oci_core_instance.server.preserve_boot_volume == false
    error_message = "boot volume must not be preserved on replacement"
  }

  assert {
    condition     = length(oci_core_instance.server.create_vnic_details) == 1 && oci_core_instance.server.create_vnic_details[0].assign_public_ip == "true" && oci_core_instance.server.create_vnic_details[0].subnet_id == oci_core_subnet.server.id
    error_message = "primary VNIC must be in the declared subnet with a public IP"
  }

  assert {
    condition     = oci_core_instance.server.availability_domain == var.availability_domain && oci_core_instance.server.compartment_id == var.compartment_ocid
    error_message = "instance must stay in the supplied availability domain and compartment"
  }

  assert {
    condition     = length(oci_core_vcn.server.cidr_blocks) == 1 && contains(tolist(oci_core_vcn.server.cidr_blocks), "10.77.0.0/24") && oci_core_vcn.server.dns_label == "portemon" && oci_core_vcn.server.compartment_id == var.compartment_ocid
    error_message = "VCN must be the fixed 10.77.0.0/24 network"
  }

  assert {
    condition     = oci_core_internet_gateway.server.vcn_id == oci_core_vcn.server.id && oci_core_internet_gateway.server.enabled == true
    error_message = "internet gateway must be enabled on the VCN"
  }

  assert {
    condition = anytrue([
      for rule in oci_core_route_table.server.route_rules :
      rule.destination == "0.0.0.0/0" && rule.destination_type == "CIDR_BLOCK" && rule.network_entity_id == oci_core_internet_gateway.server.id
    ])
    error_message = "route table must route IPv4 to the internet gateway"
  }

  assert {
    condition     = oci_core_subnet.server.cidr_block == "10.77.0.0/28" && oci_core_subnet.server.dns_label == "server" && oci_core_subnet.server.route_table_id == oci_core_route_table.server.id
    error_message = "subnet must be the fixed regional 10.77.0.0/28 block"
  }

  assert {
    condition     = contains(oci_core_subnet.server.security_list_ids, oci_core_security_list.server.id)
    error_message = "subnet must use only the explicit security list"
  }

  assert {
    condition = anytrue([
      for rule in oci_core_security_list.server.ingress_security_rules :
      rule.protocol == "6" && rule.source == "203.0.113.10/32" && rule.tcp_options[0].min == 22 && rule.tcp_options[0].max == 22
    ])
    error_message = "SSH ingress must allow port 22 only from the supplied operator CIDRs"
  }

  assert {
    condition = !anytrue([
      for rule in oci_core_security_list.server.ingress_security_rules :
      rule.source == "0.0.0.0/0" && rule.protocol == "6" && length(rule.tcp_options) > 0 && (
        (rule.tcp_options[0].min <= 80 && rule.tcp_options[0].max >= 80) ||
        (rule.tcp_options[0].min <= 443 && rule.tcp_options[0].max >= 443)
      )
    ])
    error_message = "no public HTTP/HTTPS ingress may exist while public activation is off"
  }

  assert {
    condition = anytrue([
      for rule in oci_core_security_list.server.ingress_security_rules :
      rule.protocol == "1" && length(rule.icmp_options) > 0 && rule.icmp_options[0].type == 3 && rule.icmp_options[0].code == 4
    ])
    error_message = "path-MTU ICMP messages must be allowed"
  }

  assert {
    condition = anytrue([
      for rule in oci_core_security_list.server.egress_security_rules :
      rule.protocol == "all" && rule.destination == "0.0.0.0/0"
    ])
    error_message = "egress must allow outbound IPv4 for packages, DNS, certificates, and backups"
  }

  assert {
    condition     = oci_core_volume.data.size_in_gbs == "50" && oci_core_volume.data.vpus_per_gb == "10" && oci_core_volume.data.availability_domain == var.availability_domain && oci_core_volume.data.compartment_id == var.compartment_ocid
    error_message = "data volume must be a separate fixed 50 GB volume"
  }

  assert {
    condition     = oci_core_volume_attachment.data.volume_id == oci_core_volume.data.id && oci_core_volume_attachment.data.instance_id == oci_core_instance.server.id
    error_message = "data volume must attach to the instance"
  }

  assert {
    condition     = oci_core_volume_attachment.data.attachment_type == "paravirtualized" && oci_core_volume_attachment.data.device == "/dev/oracleoci/oraclevdb" && oci_core_volume_attachment.data.is_read_only == false
    error_message = "data attachment must be writable paravirtualized at the fixed device"
  }

  assert {
    condition     = oci_objectstorage_bucket.backups.name == var.backup_bucket_name && oci_objectstorage_bucket.backups.namespace == var.object_storage_namespace && oci_objectstorage_bucket.backups.compartment_id == var.compartment_ocid
    error_message = "backup bucket must use the supplied name, namespace, and compartment"
  }

  assert {
    condition     = oci_objectstorage_bucket.backups.access_type == "NoPublicAccess" && oci_objectstorage_bucket.backups.storage_tier == "Standard" && oci_objectstorage_bucket.backups.auto_tiering == "Disabled" && oci_objectstorage_bucket.backups.versioning == "Disabled"
    error_message = "backup bucket must be private Standard storage without versioning or auto-tiering"
  }

  assert {
    condition     = oci_identity_policy.backups.compartment_id == var.compartment_ocid
    error_message = "backup policy must be scoped to the supplied compartment"
  }

  assert {
    condition     = contains(oci_identity_policy.backups.statements, "Allow group id ${var.backup_group_ocid} to read buckets in compartment id ${var.compartment_ocid} where target.bucket.name = '${var.backup_bucket_name}'")
    error_message = "backup policy must read only the backup bucket"
  }

  assert {
    condition     = contains(oci_identity_policy.backups.statements, "Allow group id ${var.backup_group_ocid} to manage objects in compartment id ${var.compartment_ocid} where all {target.bucket.name = '${var.backup_bucket_name}', any {request.permission = 'OBJECT_INSPECT', request.permission = 'OBJECT_READ', request.permission = 'OBJECT_CREATE', request.permission = 'OBJECT_OVERWRITE', request.permission = 'OBJECT_DELETE'}}")
    error_message = "backup policy must manage objects only in the backup bucket with inspect/read/create/overwrite/delete"
  }

  assert {
    condition     = output.runtime_config.format == "portemon-runtime-v1" && output.runtime_config.public_enabled == false && output.runtime_config.public_hostname == null
    error_message = "runtime configuration output must report public activation off"
  }
}

run "public_enabled_with_hostname" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = "service.example.com"
  }

  assert {
    condition = anytrue([
      for rule in oci_core_security_list.server.ingress_security_rules :
      rule.protocol == "6" && rule.source == "0.0.0.0/0" && length(rule.tcp_options) > 0 && rule.tcp_options[0].min <= 80 && rule.tcp_options[0].max >= 80
    ])
    error_message = "public activation must allow TCP 80 from any IPv4 source"
  }

  assert {
    condition = anytrue([
      for rule in oci_core_security_list.server.ingress_security_rules :
      rule.protocol == "6" && rule.source == "0.0.0.0/0" && length(rule.tcp_options) > 0 && rule.tcp_options[0].min <= 443 && rule.tcp_options[0].max >= 443
    ])
    error_message = "public activation must allow TCP 443 from any IPv4 source"
  }

  assert {
    condition     = oci_core_instance.server.shape == "VM.Standard.A1.Flex" && oci_core_instance.server.shape_config[0].ocpus == 1 && oci_core_instance.server.shape_config[0].memory_in_gbs == 6 && oci_core_instance.server.source_details[0].boot_volume_size_in_gbs == "50"
    error_message = "public activation must not change the fixed instance envelope"
  }

  assert {
    condition     = oci_core_volume.data.size_in_gbs == "50" && oci_core_volume_attachment.data.device == "/dev/oracleoci/oraclevdb"
    error_message = "public activation must not change the data volume"
  }

  assert {
    condition     = !strcontains(try(base64decode(oci_core_instance.server.metadata["user_data"]), ""), "service.example.com")
    error_message = "public hostname must not appear in instance user-data"
  }

  assert {
    condition     = oci_core_instance.server.metadata["ssh_authorized_keys"] == var.ssh_authorized_key
    error_message = "instance metadata must contain only the supplied public SSH key outside cloud-init"
  }

  assert {
    condition     = output.runtime_config.format == "portemon-runtime-v1" && output.runtime_config.public_enabled == true && output.runtime_config.public_hostname == "service.example.com"
    error_message = "runtime configuration output must report the enabled hostname"
  }
}

run "world_open_ssh_rejected" {
  command = plan

  variables {
    ssh_allowed_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.ssh_allowed_cidrs]
}

run "empty_ssh_cidrs_rejected" {
  command = plan

  variables {
    ssh_allowed_cidrs = []
  }

  expect_failures = [var.ssh_allowed_cidrs]
}

run "ipv6_ssh_cidr_rejected" {
  command = plan

  variables {
    ssh_allowed_cidrs = ["::/0"]
  }

  expect_failures = [var.ssh_allowed_cidrs]
}

run "malformed_ssh_cidr_rejected" {
  command = plan

  variables {
    ssh_allowed_cidrs = ["not-a-cidr"]
  }

  expect_failures = [var.ssh_allowed_cidrs]
}

run "hostname_with_scheme_rejected" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = "https://service.example.com/path"
  }

  expect_failures = [var.public_hostname]
}

run "hostname_with_port_rejected" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = "service.example.com:8443"
  }

  expect_failures = [var.public_hostname]
}

run "uppercase_hostname_rejected" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = "Service.Example.COM"
  }

  expect_failures = [var.public_hostname]
}

run "wildcard_hostname_rejected" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = "*.example.com"
  }

  expect_failures = [var.public_hostname]
}

run "ip_literal_hostname_rejected" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = "192.0.2.1"
  }

  expect_failures = [var.public_hostname]
}

run "enabled_without_hostname_rejected" {
  command = plan

  variables {
    public_enabled  = true
    public_hostname = null
  }

  expect_failures = [var.public_hostname]
}

run "private_key_rejected" {
  command = plan

  variables {
    ssh_authorized_key = "-----BEGIN OPENSSH PRIVATE KEY-----"
  }

  expect_failures = [var.ssh_authorized_key]
}
