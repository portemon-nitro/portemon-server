# Application root: the constrained single-host stack. One A1.Flex
# instance (1 OCPU / 6 GB), a 50 GB boot volume, and a separate
# 50 GB data volume that carries the database. Public ingress exists
# only when public activation is explicitly enabled with a hostname.
# Hostname and activation never enter instance metadata, so changing
# them cannot replace the instance or rerun cloud-init.

terraform {
  required_version = "1.17.3"

  required_providers {
    oci = {
      source  = "oracle/oci"
      version = "9.16.0"
    }
  }

  # Partial backend configuration: bucket, namespace, region, and
  # key come from an ignored backend config file at init time.
  backend "oci" {}
}

provider "oci" {
  tenancy_ocid = var.tenancy_ocid
  region       = var.home_region
}

locals {
  caddy_version = "2.11.9"
  # SHA-256 of caddy_2.11.9_linux_arm64.deb from the pinned Caddy
  # release. The host bootstrap verifies this before installing.
  caddy_arm64_deb_sha256 = "a226cafaddf2db7f392d232cecccc8b3bfaf8b2919f65d80e5e6aed15a97fe66"
  operator_user          = "ubuntu"
}

resource "oci_core_vcn" "server" {
  compartment_id = var.compartment_ocid
  cidr_blocks    = ["10.77.0.0/24"]
  dns_label      = "portemon"
  display_name   = "portemon-server"
}

resource "oci_core_internet_gateway" "server" {
  compartment_id = var.compartment_ocid
  vcn_id         = oci_core_vcn.server.id
  enabled        = true
  display_name   = "portemon-server"
}

resource "oci_core_route_table" "server" {
  compartment_id = var.compartment_ocid
  vcn_id         = oci_core_vcn.server.id
  display_name   = "portemon-server"

  route_rules {
    destination       = "0.0.0.0/0"
    destination_type  = "CIDR_BLOCK"
    network_entity_id = oci_core_internet_gateway.server.id
  }
}

resource "oci_core_security_list" "server" {
  compartment_id = var.compartment_ocid
  vcn_id         = oci_core_vcn.server.id
  display_name   = "portemon-server"

  dynamic "ingress_security_rules" {
    for_each = var.ssh_allowed_cidrs
    content {
      protocol = "6"
      source   = ingress_security_rules.value

      tcp_options {
        min = 22
        max = 22
      }
    }
  }

  dynamic "ingress_security_rules" {
    for_each = var.public_enabled ? [80, 443] : []
    content {
      protocol = "6"
      source   = "0.0.0.0/0"

      tcp_options {
        min = ingress_security_rules.value
        max = ingress_security_rules.value
      }
    }
  }

  ingress_security_rules {
    protocol = "1"
    source   = "0.0.0.0/0"

    icmp_options {
      type = 3
      code = 4
    }
  }

  egress_security_rules {
    protocol    = "all"
    destination = "0.0.0.0/0"
  }
}

resource "oci_core_subnet" "server" {
  compartment_id    = var.compartment_ocid
  vcn_id            = oci_core_vcn.server.id
  cidr_block        = "10.77.0.0/28"
  dns_label         = "server"
  display_name      = "portemon-server"
  route_table_id    = oci_core_route_table.server.id
  security_list_ids = [oci_core_security_list.server.id]
}

locals {
  cloud_init = templatefile("${path.module}/../../deploy/cloud-init.yaml.tftpl", {
    caddy_version              = local.caddy_version
    caddy_sha256               = local.caddy_arm64_deb_sha256
    operator_user              = local.operator_user
    portemon_service           = base64encode(file("${path.module}/../../deploy/portemon.service"))
    require_data_volume_script = base64encode(file("${path.module}/../../scripts/require-data-volume.sh"))
    backup_script              = base64encode(file("${path.module}/../../scripts/backup.sh"))
    restore_script             = base64encode(file("${path.module}/../../scripts/restore.sh"))
    backup_service             = base64encode(file("${path.module}/../../deploy/portemon-backup.service"))
    backup_timer               = base64encode(file("${path.module}/../../deploy/portemon-backup.timer"))
    backup_maintenance_service = base64encode(file("${path.module}/../../deploy/portemon-backup-maintenance.service"))
    backup_maintenance_timer   = base64encode(file("${path.module}/../../deploy/portemon-backup-maintenance.timer"))
    backup_config_example      = base64encode(file("${path.module}/../../deploy/backup-config.example"))
  })
}

resource "oci_core_instance" "server" {
  compartment_id       = var.compartment_ocid
  availability_domain  = var.availability_domain
  display_name         = "portemon-server"
  shape                = "VM.Standard.A1.Flex"
  preserve_boot_volume = false

  shape_config {
    ocpus         = 1
    memory_in_gbs = 6
  }

  source_details {
    source_type             = "image"
    source_id               = var.image_ocid
    boot_volume_size_in_gbs = 50
    boot_volume_vpus_per_gb = 10
  }

  create_vnic_details {
    subnet_id        = oci_core_subnet.server.id
    assign_public_ip = true
  }

  metadata = {
    ssh_authorized_keys = var.ssh_authorized_key
    user_data           = base64encode(local.cloud_init)
  }
}

resource "oci_core_volume" "data" {
  compartment_id      = var.compartment_ocid
  availability_domain = var.availability_domain
  display_name        = "portemon-server-data"
  size_in_gbs         = 50
  vpus_per_gb         = 10

  lifecycle {
    prevent_destroy = true
  }
}

resource "oci_core_volume_attachment" "data" {
  instance_id     = oci_core_instance.server.id
  volume_id       = oci_core_volume.data.id
  attachment_type = "paravirtualized"
  device          = "/dev/oracleoci/oraclevdb"
  is_read_only    = false
  # In-transit encryption between host and volume.
  is_pv_encryption_in_transit_enabled = true
}

resource "oci_objectstorage_bucket" "backups" {
  name           = var.backup_bucket_name
  namespace      = var.object_storage_namespace
  compartment_id = var.compartment_ocid
  access_type    = "NoPublicAccess"
  storage_tier   = "Standard"
  auto_tiering   = "Disabled"
  versioning     = "Disabled"

  lifecycle {
    prevent_destroy = true
  }
}

resource "oci_identity_policy" "backups" {
  name           = "portemon-server-backups"
  description    = "Backup-bucket access for the portemon-server backup group."
  compartment_id = var.compartment_ocid

  statements = [
    "Allow group id ${var.backup_group_ocid} to read buckets in compartment id ${var.compartment_ocid} where target.bucket.name = '${var.backup_bucket_name}'",
    "Allow group id ${var.backup_group_ocid} to manage objects in compartment id ${var.compartment_ocid} where all {target.bucket.name = '${var.backup_bucket_name}', any {request.permission = 'OBJECT_INSPECT', request.permission = 'OBJECT_READ', request.permission = 'OBJECT_CREATE', request.permission = 'OBJECT_OVERWRITE', request.permission = 'OBJECT_DELETE'}}",
  ]
}
