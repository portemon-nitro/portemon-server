# Inputs for the single-host application root. Account values come
# from the recovered tenancy; there are no placeholder defaults.
# Public activation stays off until a real domain exists.

variable "tenancy_ocid" {
  type        = string
  description = "OCID of the recovered tenancy."

  validation {
    condition     = length(trimspace(var.tenancy_ocid)) > 0
    error_message = "tenancy_ocid must not be empty."
  }
}

variable "compartment_ocid" {
  type        = string
  description = "OCID of the existing compartment holding every declared resource and policy."

  validation {
    condition     = length(trimspace(var.compartment_ocid)) > 0
    error_message = "compartment_ocid must not be empty."
  }
}

variable "home_region" {
  type        = string
  description = "The tenancy home region. The operator verifies this against the recovered account before a real plan."

  validation {
    condition     = length(trimspace(var.home_region)) > 0
    error_message = "home_region must not be empty."
  }
}

variable "object_storage_namespace" {
  type        = string
  description = "Object Storage namespace of the recovered tenancy, as returned by the account."

  validation {
    condition     = length(trimspace(var.object_storage_namespace)) > 0
    error_message = "object_storage_namespace must not be empty."
  }
}

variable "backup_bucket_name" {
  type        = string
  description = "Lowercase name of the dedicated private backup bucket holding the OCI restic repository."

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9._-]*$", var.backup_bucket_name)) && var.backup_bucket_name == lower(var.backup_bucket_name)
    error_message = "backup_bucket_name must be a lowercase bucket name."
  }
}

variable "backup_group_ocid" {
  type        = string
  description = "OCID of the existing backup group. The separately installed OCI Customer Secret Key belongs to a user in this group."

  validation {
    condition     = length(trimspace(var.backup_group_ocid)) > 0
    error_message = "backup_group_ocid must not be empty."
  }
}

variable "availability_domain" {
  type        = string
  description = "Actual availability domain name in the home region, used by the instance and the data volume."

  validation {
    condition     = length(trimspace(var.availability_domain)) > 0
    error_message = "availability_domain must not be empty."
  }
}

variable "image_ocid" {
  type        = string
  description = "Pinned Ubuntu 24.04 ARM64 platform image OCID for the home region. No mutable lookup is used."

  validation {
    condition     = length(trimspace(var.image_ocid)) > 0
    error_message = "image_ocid must not be empty."
  }
}

variable "ssh_authorized_key" {
  type        = string
  description = "The operator's public SSH key. Private key material is rejected."

  validation {
    condition     = can(regex("^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp256|ecdsa-sha2-nistp384|ecdsa-sha2-nistp521) [A-Za-z0-9+/=]+( .*)?$", var.ssh_authorized_key))
    error_message = "ssh_authorized_key must be a single public SSH key."
  }
}

variable "ssh_allowed_cidrs" {
  type        = set(string)
  description = "Nonempty set of operator IPv4 CIDRs allowed to reach SSH. The stack does not configure IPv6."

  validation {
    condition = length(var.ssh_allowed_cidrs) > 0 && alltrue([
      for cidr in var.ssh_allowed_cidrs :
      can(regex("^([0-9]{1,3}\\.){3}[0-9]{1,3}/[0-9]{1,2}$", cidr)) &&
      can(cidrnetmask(cidr)) &&
      cidr != "0.0.0.0/0"
    ])
    error_message = "ssh_allowed_cidrs must be a nonempty set of valid IPv4 CIDRs and must not contain 0.0.0.0/0."
  }
}

variable "public_enabled" {
  type        = bool
  description = "Enables public HTTP/HTTPS ingress. Off by default; enabling also requires a valid public_hostname."
  default     = false
}

variable "public_hostname" {
  type        = string
  description = "Lowercase ASCII DNS hostname for public HTTPS (punycode for IDNs). No scheme, path, port, wildcard, or IP literal."
  default     = null

  validation {
    condition = var.public_hostname == null ? !var.public_enabled : (
      can(regex("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$", var.public_hostname)) &&
      !can(regex("^[0-9]+\\.[0-9]+\\.[0-9]+\\.[0-9]+$", var.public_hostname))
    )
    error_message = "public_hostname must be a lowercase DNS hostname when set, and is required when public activation is enabled."
  }
}
