# Non-secret operating outputs for manual deployment and recovery.
# No credentials, keys, or user-data are exposed.

output "instance_public_ip" {
  description = "Public IP of the single server instance (SSH administration only)."
  value       = oci_core_instance.server.public_ip
}

output "data_volume_ocid" {
  description = "OCID of the persistent data volume."
  value       = oci_core_volume.data.id
}

output "dns_a_record" {
  description = "The A record to create for the public hostname, present only when a hostname is supplied."
  value = var.public_hostname == null ? null : {
    hostname = var.public_hostname
    ip       = oci_core_instance.server.public_ip
  }
}

output "backup_bucket_name" {
  description = "Name of the private backup bucket holding the OCI restic repository."
  value       = oci_objectstorage_bucket.backups.name
}

output "backup_bucket_endpoint" {
  description = "S3-compatible Object Storage endpoint for the backup bucket."
  value       = "https://${var.object_storage_namespace}.compat.objectstorage.${var.home_region}.oraclecloud.com"
}

output "runtime_config" {
  description = "Typed non-secret runtime configuration consumed by scripts/deploy.sh via --runtime-config."
  value = {
    format          = "portemon-runtime-v1"
    public_enabled  = var.public_enabled
    public_hostname = var.public_enabled ? var.public_hostname : null
  }
}
