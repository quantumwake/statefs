# A new RDS PostgreSQL instance for the directory, in the private
# subnets. Its security group admits the EKS cluster security group on
# 5432 and nothing else. It is not publicly accessible.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    aws    = { source = "hashicorp/aws", version = ">= 6.0" }
    random = { source = "hashicorp/random", version = ">= 3.7" }
  }
}

variable "name" {
  description = "DB instance identifier. Unique in the account and region."
  type        = string
}

variable "vpc_id" {
  description = "VPC of the database."
  type        = string
}

variable "subnet_ids" {
  description = "Private subnets for the DB subnet group (two zones at least)."
  type        = list(string)
}

variable "client_security_group_id" {
  description = "The only security group admitted on 5432: the EKS cluster security group."
  type        = string
}

variable "postgres_version" {
  description = "PostgreSQL major version."
  type        = string
  default     = "16"
}

variable "instance_class" {
  description = "RDS instance class."
  type        = string
}

variable "allocated_storage_gib" {
  description = "Storage in GiB. It grows on its own up to 5x this."
  type        = number
  default     = 20
}

variable "multi_az" {
  description = "Keep a standby in a second zone."
  type        = bool
  default     = false
}

variable "backup_retention_days" {
  description = "Days of automated backups."
  type        = number
  default     = 7
}

variable "database" {
  description = "Name of the database the directory uses."
  type        = string
  default     = "statefs"
}

variable "user" {
  description = "Master user name the directory signs in as."
  type        = string
  default     = "statefs"
}

variable "tags" {
  description = "Tags on every resource."
  type        = map(string)
  default     = {}
}

resource "aws_db_subnet_group" "this" {
  name       = var.name
  subnet_ids = var.subnet_ids
  tags       = var.tags
}

resource "aws_security_group" "db" {
  name        = "${var.name}-db"
  description = "statefs ${var.name}: PostgreSQL from the EKS cluster only"
  vpc_id      = var.vpc_id
  tags        = merge(var.tags, { Name = "${var.name}-db" })
}

resource "aws_vpc_security_group_ingress_rule" "from_cluster" {
  security_group_id            = aws_security_group.db.id
  description                  = "PostgreSQL from the EKS cluster security group"
  ip_protocol                  = "tcp"
  from_port                    = 5432
  to_port                      = 5432
  referenced_security_group_id = var.client_security_group_id
}

# Letters and digits only: RDS refuses some symbols, and the DSN needs
# no escaping. It is in Terraform state.
resource "random_password" "db" {
  length  = 40
  special = false
}

resource "aws_db_instance" "this" {
  identifier                 = var.name
  engine                     = "postgres"
  engine_version             = var.postgres_version
  instance_class             = var.instance_class
  allocated_storage          = var.allocated_storage_gib
  max_allocated_storage      = var.allocated_storage_gib * 5
  storage_type               = "gp3"
  storage_encrypted          = true
  db_name                    = var.database
  username                   = var.user
  password                   = random_password.db.result
  db_subnet_group_name       = aws_db_subnet_group.this.name
  vpc_security_group_ids     = [aws_security_group.db.id]
  publicly_accessible        = false
  multi_az                   = var.multi_az
  backup_retention_period    = var.backup_retention_days
  auto_minor_version_upgrade = true
  deletion_protection        = true
  skip_final_snapshot        = false
  final_snapshot_identifier  = "${var.name}-final"
  copy_tags_to_snapshot      = true
  tags                       = var.tags

  lifecycle {
    # The directory's tenants, identities and keys live here. Removing
    # the instance takes a deliberate edit: see docs/guides/self-host.md.
    prevent_destroy = true
  }
}

locals {
  dsn = format(
    "postgres://%s:%s@%s:%d/%s?sslmode=require",
    aws_db_instance.this.username,
    random_password.db.result,
    aws_db_instance.this.address,
    aws_db_instance.this.port,
    aws_db_instance.this.db_name,
  )
}

output "id" {
  description = "DB instance identifier."
  value       = aws_db_instance.this.identifier
}

output "host" {
  description = "Private DNS name of the instance."
  value       = aws_db_instance.this.address
}

output "port" {
  description = "PostgreSQL port."
  value       = aws_db_instance.this.port
}

output "dsn" {
  description = "Connection string for the directory (TLS required). Holds the password."
  value       = local.dsn
  sensitive   = true
}

output "security_group_id" {
  description = "The database's security group."
  value       = aws_security_group.db.id
}

output "ready" {
  description = "Known once the instance exists and admits the cluster: install the directory after it."
  value       = "${aws_db_instance.this.id}/${aws_vpc_security_group_ingress_rule.from_cluster.id}"
}

output "admitted_security_group_id" {
  description = "The one security group admitted on 5432, for tests and review."
  value       = aws_vpc_security_group_ingress_rule.from_cluster.referenced_security_group_id
}
