# A private cluster: no public endpoint, reached with kubectl through the Norkeel API.
resource "norkeel_cluster" "this" {
  name            = "prod"
  region          = "eu-fi"
  k8s_version     = "1.37"
  public_endpoint = false
}

# Creating this mints a token for this kubeconfig only; destroying it revokes the token.
# The content is a credential: keep the state secret.
resource "norkeel_api_kubeconfig" "this" {
  cluster_id = norkeel_cluster.this.id
}

resource "local_sensitive_file" "kubeconfig" {
  content  = norkeel_api_kubeconfig.this.content
  filename = "${path.module}/kubeconfig.yaml"
}
