# Non-secret values needed to initialize the native OCI backend of
# the application root. The state key is fixed by convention.

output "backend_bucket" {
  description = "Terraform state bucket name for the application root backend."
  value       = oci_objectstorage_bucket.state.name
}

output "backend_namespace" {
  description = "Object Storage namespace for the application root backend."
  value       = oci_objectstorage_bucket.state.namespace
}

output "backend_region" {
  description = "Region for the application root backend."
  value       = var.home_region
}

output "backend_key" {
  description = "Fixed state object key for the application root."
  value       = "portemon-server/terraform.tfstate"
}
