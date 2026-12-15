# Publishing agentflow.systems

The AgentFlow playground workflow builds the public site on every PR.
A push to main publishes only the generated dist directory to the GitHub
Pages origin at https://omniaura.github.io/agentflow/. The build has read-only
repository access. The isolated deploy job uses the GitHub Pages environment
and short-lived workflow credentials.

Cloudflare serves that origin at https://agentflow.systems/. Use the custom
domain to run the playground because asset paths are relative to the domain
root. Compare /version.txt on the custom domain with the workflow commit
and run a sample prompt. Allow for GitHub Pages cache propagation.

To roll back a change, revert it through a reviewed PR. To retry publication,
run AgentFlow playground from the current main branch. No Cloudflare token
or manual asset upload is needed.
