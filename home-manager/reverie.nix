# Home Manager module for reverie.
#
# Registers the reverie MCP server under programs.mcp.servers and, when
# enabled, turns on the root-level MCP integrations of the supported
# coding agents/editors, each gated on programs.reverie.enableClientMcpIntegrations
# (master switch, default true) AND that client being enabled.
# Assumes the corresponding home-manager client modules are imported
# (enabling an integration for a module that is not imported would fail
# evaluation anyway). Flags are mkDefault so any individual client can
# opt out by setting its enableMcpIntegration flag explicitly.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.programs.reverie;
in
{
  options.programs.reverie = {
    enable = lib.mkEnableOption "the reverie persistent-memory MCP server";

    enableClientMcpIntegrations = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Whether to enable each supported client's MCP integration when that
        client itself is enabled. Set to false to register the server under
        programs.mcp.servers only, without touching any client's
        enableMcpIntegration flag.
      '';
    };

    package = lib.mkPackageOption pkgs "reverie" {
      example = "inputs.reverie.packages.x86_64-linux.default";
    };
  };

  config = lib.mkIf cfg.enable {
    # Central mcp.json under $XDG_CONFIG_HOME/mcp/; the per-client
    # integrations below merge from programs.mcp.servers regardless, but
    # enabling keeps the canonical file in sync for anything else reading it.
    programs.mcp = {
      enable = lib.mkDefault true;
      servers.reverie = {
        command = "${cfg.package}/bin/reverie";
        args = [ "serve" ];
        enabled = true;
      };
    };

    programs.antigravity-cli =
      lib.mkIf (cfg.enableClientMcpIntegrations && config.programs."antigravity-cli".enable)
        {
          enableMcpIntegration = lib.mkDefault true;
        };
    programs."claude-code" =
      lib.mkIf (cfg.enableClientMcpIntegrations && config.programs."claude-code".enable)
        {
          enableMcpIntegration = lib.mkDefault true;
        };
    programs.codex = lib.mkIf (cfg.enableClientMcpIntegrations && config.programs.codex.enable) {
      enableMcpIntegration = lib.mkDefault true;
    };
    programs.crush = lib.mkIf (cfg.enableClientMcpIntegrations && config.programs.crush.enable) {
      enableMcpIntegration = lib.mkDefault true;
    };
    programs."github-copilot-cli" =
      lib.mkIf (cfg.enableClientMcpIntegrations && config.programs."github-copilot-cli".enable)
        {
          enableMcpIntegration = lib.mkDefault true;
        };
    programs.opencode = lib.mkIf (cfg.enableClientMcpIntegrations && config.programs.opencode.enable) {
      enableMcpIntegration = lib.mkDefault true;
    };
    programs."warp-terminal" =
      lib.mkIf (cfg.enableClientMcpIntegrations && config.programs."warp-terminal".enable)
        {
          enableMcpIntegration = lib.mkDefault true;
        };
    programs."zed-editor" =
      lib.mkIf (cfg.enableClientMcpIntegrations && config.programs."zed-editor".enable)
        {
          enableMcpIntegration = lib.mkDefault true;
        };
  };
}
