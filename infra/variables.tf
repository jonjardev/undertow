variable "project_id" {
  description = "Google Cloud project to deploy into."
  type        = string
}

variable "region" {
  description = "Region for everything. One region keeps traffic between services free and fast."
  type        = string
  default     = "europe-west1"
}

variable "image" {
  description = "Container image to run, including its tag."
  type        = string
}

variable "invokers" {
  description = "Who may open the site, for example [\"user:you@example.com\"]."
  type        = list(string)
  default     = []

  validation {
    condition     = length(setintersection(var.invokers, ["allUsers", "allAuthenticatedUsers"])) == 0
    error_message = "The app has no logins, so a public site would let anyone upload. Add authentication before opening it up."
  }
}

variable "min_instances" {
  description = "0 scales to nothing when idle. Use 1 so queued transcodes never wait for a visitor."
  type        = number
  default     = 0
}

variable "protect_data" {
  description = "Refuse to destroy the database and a bucket that still holds audio."
  type        = bool
  default     = true
}

variable "secret_version" {
  description = "Increase by one to rotate the database password and signing key. Links already handed out stop working, and players renew them."
  type        = number
  default     = 1
}
