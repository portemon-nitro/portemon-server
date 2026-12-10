# Bootstrap root: creates the private, versioned bucket that holds
# Terraform state for the application root, plus the least-privilege
# policy granting the existing operator group access to that one
# bucket. This root uses local state, which the operator exports to
# the recovery kit after apply.

terraform {
  required_version = "1.17.3"

  required_providers {
    oci = {
      source  = "oracle/oci"
      version = "9.16.0"
    }
  }
}

provider "oci" {
  tenancy_ocid = var.tenancy_ocid
  region       = var.home_region
}

resource "oci_objectstorage_bucket" "state" {
  name           = var.state_bucket_name
  namespace      = var.object_storage_namespace
  compartment_id = var.compartment_ocid
  access_type    = "NoPublicAccess"
  storage_tier   = "Standard"
  auto_tiering   = "Disabled"
  versioning     = "Enabled"

  lifecycle {
    prevent_destroy = true
  }
}

resource "oci_identity_policy" "state" {
  name           = "portemon-server-state"
  description    = "State-bucket access for the portemon-server operator group."
  compartment_id = var.compartment_ocid

  statements = [
    "Allow group id ${var.operator_group_ocid} to read buckets in compartment id ${var.compartment_ocid} where target.bucket.name = '${var.state_bucket_name}'",
    "Allow group id ${var.operator_group_ocid} to manage objects in compartment id ${var.compartment_ocid} where all {target.bucket.name = '${var.state_bucket_name}', any {request.permission = 'OBJECT_INSPECT', request.permission = 'OBJECT_READ', request.permission = 'OBJECT_CREATE', request.permission = 'OBJECT_OVERWRITE', request.permission = 'OBJECT_DELETE'}}",
  ]
}
