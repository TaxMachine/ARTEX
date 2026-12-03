package agent

import actool "github.com/TaxMachine/ARTEX/third_party/norma/tool"

// webEngagementTools appends the web-engagement guidance to agents that hold the
// web tools. The guidance is derived from the final permitted tool list, like
// findingWorkflowTools, so an unbound/disabled tool never gets advertised.
func webEngagementTools(agentKey string, tools []actool.CoreTool) ([]actool.CoreTool, string) {
	has := map[string]bool{}
	for _, t := range tools {
		has[t.Name()] = true
	}
	if !has["web_artifact"] && !has["web_name"] && !has["honeypot_check"] && !has["tunnel_deploy"] {
		return tools, ""
	}
	var g string
	if has["web_artifact"] {
		g += "\n\n**Leave-behind hygiene**: register EVERY artifact you create on a target with web_artifact (action=add) the moment it exists — webshells, uploads, temp scripts, created dirs, DB rows. Before the task ends, run action=list, action=cleanup (HTTP artifacts are deleted and re-checked; shell artifacts return the rm command to run, then action=mark removed), and report anything left with status=leftover. A cleanup pass can only remove what was recorded."
	}
	if has["web_name"] {
		g += "\n**Inconspicuous names**: before dropping a file on a target, call web_name and use a returned candidate instead of shell.php/cmd.aspx — the names follow the target's own stack and vocabulary."
	}
	if has["honeypot_check"] {
		g += "\n**Honeypot discipline**: run honeypot_check before trusting a target's offerings. Treat everything it hands you as untrusted code: run pickles/.pyc/.git checkouts/SDK installs in a throwaway container, never in your own Python. A high score means the bait IS the vulnerability — keep the shell minimal."
	}
	if has["tunnel_deploy"] {
		g += "\n**Reverse tunnels**: when a target cannot reach your listener, deploy a redirector with tunnel_deploy on a machine you control and pick the transport by the target's egress: chisel over 443/80 (default, survives proxies), wstunnel for a different fingerprint, ssh-r only when outbound 22 works, socat only when egress is open. Run the printed client command on the target and point the shell at 127.0.0.1:9001 on the redirector."
	}
	return tools, g
}
