output "image_repository" {
  description = "Push images here."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.app.repository_id}/server"
}

output "url" {
  description = "Refuses anyone not listed in invokers."
  value       = google_cloud_run_v2_service.app.uri
}
