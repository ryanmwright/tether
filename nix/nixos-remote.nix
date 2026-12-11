# Remote-side setup for machines you connect to with tether.
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.tether.remote;
in
{
  options.tether.remote = {
    enable = lib.mkEnableOption "setup for machines that tether connects to";

    mounts.enable = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Let tether mount your local directories on this machine: installs
        sshfs and enables FUSE (the setuid fusermount wrappers).
      '';
    };

    usb = {
      enable = lib.mkEnableOption ''
        attaching USB devices shared with tether (USB/IP): installs usbip,
        loads the vhci-hcd kernel module, and lets {option}`tether.remote.usb.users`
        run usbip as root without a password
      '';

      users = lib.mkOption {
        type = with lib.types; listOf str;
        default = [ ];
        example = [ "alice" ];
        description = "Users who may attach devices (run usbip through passwordless sudo).";
      };
    };

    gpg = {
      enable = lib.mkOption {
        type = lib.types.bool;
        default = true;
        description = ''
          Prepare this machine to receive a forwarded gpg-agent: install
          GnuPG, and let sshd replace stale forwarded sockets
          (`StreamLocalBindUnlink`). This machine must not run a gpg-agent of
          its own, so `programs.gnupg.agent.enable` must stay off.
        '';
      };

      sshAuthSock = lib.mkOption {
        type = lib.types.bool;
        default = true;
        description = ''
          In SSH sessions, point `SSH_AUTH_SOCK` at the gpg-agent SSH socket,
          where tether forwards your local agent when a profile sets
          `gpg_ssh = true`.
        '';
      };
    };

    waypipe = {
      enable = lib.mkEnableOption ''
        running remote apps for tether (`[[profiles.NAME.apps]]`, `tether app run`):
        installs waypipe, and dbus-daemon for the apps' private buses
      '';

      package = lib.mkPackageOption pkgs "waypipe" { };

      x11 = lib.mkEnableOption ''
        X11 apps (`x11 = true` on an app): installs xwayland-satellite, which
        waypipe runs to give the app an X server
      '';

      keepAwake = {
        enable = lib.mkEnableOption ''
          keeping this machine awake while remote apps run. A polkit rule lets
          {option}`tether.remote.waypipe.keepAwake.users` block sleep and idle
          from an SSH session, which tether's launch script does while an app
          runs. Off by default: an app left open elsewhere would keep this
          machine from sleeping
        '';

        users = lib.mkOption {
          type = with lib.types; listOf str;
          default = [ ];
          example = [ "alice" ];
          description = "Users whose remote apps keep this machine awake.";
        };
      };
    };
  };

  config = lib.mkIf cfg.enable (
    lib.mkMerge [
      (lib.mkIf cfg.mounts.enable {
        environment.systemPackages = [ pkgs.sshfs ];
        programs.fuse.enable = true;
      })

      (lib.mkIf cfg.usb.enable (
        let
          usbip = config.boot.kernelPackages.usbip;
        in
        {
          assertions = [
            {
              assertion = cfg.usb.users != [ ];
              message = "tether.remote.usb.users: name the users who may attach USB devices.";
            }
          ];
          environment.systemPackages = [ usbip ];
          boot.kernelModules = [ "vhci-hcd" ];
          security.sudo.extraRules = [
            {
              users = cfg.usb.users;
              commands =
                map
                  (command: {
                    inherit command;
                    options = [ "NOPASSWD" ];
                  })
                  [
                    "${usbip}/bin/usbip"
                    "/run/current-system/sw/bin/usbip"
                  ];
            }
          ];
        }
      ))

      (lib.mkIf cfg.gpg.enable {
        assertions = [
          {
            assertion = !config.programs.gnupg.agent.enable;
            message = ''
              tether.remote.gpg: programs.gnupg.agent.enable starts a gpg-agent on this
              machine that competes with the one tether forwards. Disable it, or set
              tether.remote.gpg.enable = false.
            '';
          }
        ];

        environment.systemPackages = [ pkgs.gnupg ];

        services.openssh.settings.StreamLocalBindUnlink = true;

        environment.extraInit = lib.mkIf cfg.gpg.sshAuthSock ''
          if [ -n "$SSH_CONNECTION" ]; then
            export SSH_AUTH_SOCK="$(${pkgs.gnupg}/bin/gpgconf --list-dirs agent-ssh-socket)"
          fi
        '';
      })

      (lib.mkIf cfg.waypipe.enable {
        environment.systemPackages = [
          cfg.waypipe.package
          pkgs.dbus
        ];
      })

      (lib.mkIf cfg.waypipe.x11 {
        environment.systemPackages = [ pkgs.xwayland-satellite ];
      })

      (lib.mkIf cfg.waypipe.keepAwake.enable {
        assertions = [
          {
            assertion = cfg.waypipe.keepAwake.users != [ ];
            message = "tether.remote.waypipe.keepAwake.users: name the users whose remote apps keep this machine awake.";
          }
        ];
        # By default only the active seat session may block sleep; tether's
        # apps run from an SSH session.
        security.polkit.enable = true;
        security.polkit.extraConfig = ''
          polkit.addRule(function(action, subject) {
            if ((action.id == "org.freedesktop.login1.inhibit-block-sleep" ||
                 action.id == "org.freedesktop.login1.inhibit-block-idle") &&
                ${builtins.toJSON cfg.waypipe.keepAwake.users}.indexOf(subject.user) >= 0) {
              return polkit.Result.YES;
            }
          });
        '';
      })
    ]
  );
}
