# Inputs for the remote-state bootstrap root. Every value comes from
# the recovered OCI account after recovery; there are no defaults and
# no placeholder values. Missing values must stop a real plan.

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
  description = "OCID of the existing compartment that will hold the state bucket and policy."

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

variable "state_bucket_name" {
  type        = string
  description = "Lowercase name of the private Terraform state bucket. Must differ from the backup bucket name."

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9._-]*$", var.state_bucket_name)) && var.state_bucket_name == lower(var.state_bucket_name)
    error_message = "state_bucket_name must be a lowercase bucket name."
  }
}

variable "operator_group_ocid" {
  type        = string
  description = "OCID of the existing operator group that receives state-bucket access. The group is established outside this stack."

  validation {
    condition     = length(trimspace(var.operator_group_ocid)) > 0
    error_message = "operator_group_ocid must not be empty."
  }
}
