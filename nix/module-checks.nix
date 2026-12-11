# Evaluation checks for the Home Manager and NixOS modules: `nix flake check`
# fails with the first message below that doesn't hold. The Home Manager
# module is evaluated against stand-ins for the few Home Manager options it
# sets, so the flake needn't depend on Home Manager.
{
  self,
  nixpkgs,
  pkgs,
}:

let
  inherit (pkgs) lib;

  hm =
    settings:
    (lib.evalModules {
      modules = [
        (import ./hm-module.nix self)
        {
          options = {
            assertions = lib.mkOption { type = with lib.types; listOf anything; };
            home.packages = lib.mkOption { type = with lib.types; listOf package; };
            home.profileDirectory = lib.mkOption { type = lib.types.str; };
            xdg.configFile = lib.mkOption { type = with lib.types; attrsOf anything; };
            systemd.user.services = lib.mkOption { type = with lib.types; attrsOf anything; };
          };
          config = {
            _module.args.pkgs = pkgs;
            home.profileDirectory = "/home/alice/.nix-profile";
            programs.tether = {
              enable = true;
            }
            // settings;
          };
        }
      ];
    }).config;

  daemonPath = c: lib.head c.systemd.user.services.tether.Service.Environment;
  waypipeBin = "PATH=${pkgs.waypipe}/bin:";

  remote =
    settings:
    (nixpkgs.lib.nixosSystem {
      inherit (pkgs.stdenv.hostPlatform) system;
      modules = [
        ./nixos-remote.nix
        {
          boot.loader.grub.enable = false;
          fileSystems."/" = {
            device = "none";
            fsType = "tmpfs";
          };
          system.stateVersion = "25.11";
          tether.remote = {
            enable = true;
          }
          // settings;
        }
      ];
    }).config;

  failed = c: map (a: a.message) (lib.filter (a: !a.assertion) c.assertions);
  hasPkg = c: p: lib.elem p c.environment.systemPackages;

  plain = remote { };
  apps = remote { waypipe.enable = true; };
  awake = remote {
    waypipe = {
      enable = true;
      keepAwake = {
        enable = true;
        users = [ "alice" ];
      };
    };
  };
  awakeNoUsers = remote { waypipe.keepAwake.enable = true; };
  x11 = remote {
    waypipe = {
      enable = true;
      x11 = true;
    };
  };

  checks = [
    {
      ok = lib.hasPrefix waypipeBin (daemonPath (hm { }));
      msg = "hm: waypipe isn't first on the daemon's PATH";
    }
    {
      ok = !lib.elem pkgs.waypipe (hm { }).home.packages;
      msg = "hm: waypipe is in home.packages";
    }
    {
      ok =
        !lib.hasInfix "waypipe" (
          daemonPath (hm {
            waypipe.enable = false;
          })
        );
      msg = "hm: waypipe is on the daemon's PATH with waypipe.enable = false";
    }
    {
      ok = !hasPkg plain pkgs.waypipe && !lib.hasInfix "inhibit-block" plain.security.polkit.extraConfig;
      msg = "remote: waypipe or the polkit rule is there without being asked for";
    }
    {
      ok =
        hasPkg apps pkgs.waypipe
        && hasPkg apps pkgs.dbus
        && !lib.hasInfix "inhibit-block" apps.security.polkit.extraConfig;
      msg = "remote: waypipe.enable should install waypipe and dbus, and not keep the machine awake";
    }
    {
      ok =
        lib.hasInfix ''["alice"].indexOf(subject.user)'' awake.security.polkit.extraConfig
        && failed awake == [ ];
      msg = "remote: keepAwake should add the polkit rule for its users";
    }
    {
      ok = failed awakeNoUsers != [ ];
      msg = "remote: keepAwake without users should fail an assertion";
    }
    {
      ok = hasPkg x11 pkgs.xwayland-satellite && !hasPkg apps pkgs.xwayland-satellite;
      msg = "remote: waypipe.x11 should install xwayland-satellite, and only it";
    }
  ];
  bad = lib.filter (c: !c.ok) checks;
in
assert lib.assertMsg (bad == [ ]) (lib.concatMapStringsSep "\n" (c: c.msg) bad);
pkgs.runCommand "tether-module-checks" { } "touch $out"
