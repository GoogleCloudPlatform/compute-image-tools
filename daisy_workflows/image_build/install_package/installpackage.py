#!/usr/bin/env python3


import logging
import os
import subprocess

import utils
from utils.common import _GetMetadataParam


def run(cmd, capture_output=True, check=True, encoding='utf-8'):
  logging.info('Run: %s', cmd)
  return subprocess.run(cmd, capture_output=capture_output,
                        check=check, encoding=encoding)


def get_mount_disk(image):
  devname = _GetMetadataParam('disks/1/device-name', raise_on_not_found=True)
  if not devname or '/' in devname or devname in ('.', '..'):
    raise ValueError(f'Invalid device name: {devname!r}')
  devicepath = f'/dev/disk/by-id/google-{devname}'
  gpt = get_part_type(devicepath) == 'gpt'

  logging.info('Partition type for %s is gpt = %s', devicepath, gpt)

  # This assumes that, for UEFI systems:
  # 1. partition 1 is the EFI system partition.
  # 2. partition 2 is the root mount for the installed system.
  #
  # Except on debian, which has out-of-order partitions.
  if gpt and 'sles' in image:
    return f'{devicepath}-part3'
  elif gpt and 'debian' not in image and 'ubuntu' not in image:
    return f'{devicepath}-part2'
  else:
    return f'{devicepath}-part1'


def get_part_type(device):
  ret = run(['blkid', '-s', 'PTTYPE', '-o', 'value', device])
  return ret.stdout.strip()


def get_distro_from_image(image):
  el_distros = ('centos', 'rhel', 'almalinux', 'rocky-linux', 'oracle-linux')
  if any([x in image for x in el_distros]):
    return 'enterprise_linux'
  elif 'debian' in image:
    return 'debian'
  elif 'ubuntu' in image:
    return 'ubuntu'
  elif 'sles' in image:
    return 'sles'
  else:
    return None


# Rebuilds RPM DB if required.
def rebuild_rpm_db(image):
  el_distros = ('rhel-8-6-sap', 'rhel-8-8-sap', 'rhel-8-10-sap')
  if any([x in image for x in el_distros]):
    logging.info('Rebuilding rpm db for %s', image)
    run(['chroot', '/mnt', 'rm', '-f', '/var/lib/rpm/__db*'])
    run(['chroot', '/mnt', 'rpm', '--rebuilddb'])
  else:
    logging.info('Image %s is not known to require rpm db rebuild', image)


# RHEL 10 uses the XFS filesystem by default for its root partition.
# xfsprogs is not present in the host environment, debian worker image in
# this case causing mount command to fail.
def install_xfs(image):
  el10_distros = ('rhel-10', 'rocky-linux-10', 'centos-stream-10')
  if any([x in image for x in el10_distros]):
    logging.info('Installing xfsprogs...')
    run(['apt-get', 'install', 'xfsprogs'])
  else:
    logging.info('Not a EL-10 image (%s), skipping xfsprogs install', image)
    return


# Enable debug logging on guest-agent related test images.
def enable_debug_logging():
  config = """

[Core]
log_level = 4
log_verbosity = 2
"""

  with open('/mnt/etc/default/instance_configs.cfg', 'a') as file:
    file.write(config)

  logging.info('Updated instance_configs.cfg to enable debug logging')


def main():
  image = utils.GetMetadataAttribute('image', raise_on_not_found=True)
  package = utils.GetMetadataAttribute('gcs_package_path',
                                       raise_on_not_found=True)
  package_name = os.path.basename(package)
  if not package_name or package_name in ('.', '..'):
    raise ValueError(f'Invalid package path: {package!r}')

  install_xfs(image)
  mount_disk = get_mount_disk(image)
  logging.info('Mount device %s at /mnt', mount_disk)
  run(['mount', mount_disk, '/mnt'])

  target_path = None

  # The rpm utility requires /dev/random to initialize GnuTLS
  logging.info('Mount dev filesystem in chroot')
  run(['mount', '-o', 'bind', '/dev', '/mnt/dev'])

  # Enable DNS resolution in the chroot, for fetching dependencies. In some
  # cases the symlink to resolv.conf will break, and needs to be unlinked.
  if os.path.islink('/mnt/etc/resolv.conf'):
    if os.path.isfile('/mnt/etc/resolv.conf'):
      os.rename('/mnt/etc/resolv.conf', '/mnt/etc/resolv.conf.bak')
      logging.info("Created backup of /mnt/etc/resolv.conf")
    else:
      target_path = os.readlink('/mnt/etc/resolv.conf')
      os.unlink('/mnt/etc/resolv.conf')
      logging.info("Removing /mnt/etc/resolv.conf link, "
      "stored target path %s", target_path)
  elif os.path.isfile('/mnt/etc/resolv.conf'):
      os.rename('/mnt/etc/resolv.conf', '/mnt/etc/resolv.conf.bak')
      logging.info("Not a link, creating backup of /mnt/etc/resolv.conf")
  utils.WriteFile('/mnt/etc/resolv.conf', utils.ReadFile('/etc/resolv.conf'))

  utils.DownloadFile(package, f'/mnt/tmp/{package_name}')

  distribution = get_distro_from_image(image)
  if distribution == 'debian':
    install_cmd = ['apt', 'install', '-y']
  elif distribution == 'enterprise_linux':
    install_cmd = ['dnf', 'install', '-y']
  # TODO(b/431239519): We're temporarily force installing debian packages
  # for testing on ubuntu images with different versioning scheme.
  # Update this once we have right packages.
  elif distribution == 'ubuntu':
    install_cmd = ['dpkg', '-i', '--force-depends']
  elif distribution == 'sles':
    install_cmd = ['rpm', '--force', '-ivh', '--nodeps']
  else:
    raise Exception('Unknown Linux distribution.')

  logging.info('Installing package %s', package_name)

  rebuild_rpm_db(image)
  run(['chroot', '/mnt', *install_cmd, f'/tmp/{package_name}'])
  if distribution == 'enterprise_linux':
    run(['chroot', '/mnt', '/sbin/setfiles', '-v', '-F',
         '/etc/selinux/targeted/contexts/files/file_contexts', '/'])

  os.remove('/mnt/etc/resolv.conf')
  # Restore resolv.conf if necessary
  if os.path.isfile('/mnt/etc/resolv.conf.bak'):
    os.rename('/mnt/etc/resolv.conf.bak', '/mnt/etc/resolv.conf')
    logging.info("Reverting to /mnt/etc/resolv.conf from backup")
  elif target_path:
    os.symlink(target_path, '/mnt/etc/resolv.conf')
    logging.info("Recreating /mnt/etc/resolv.conf link to %s", target_path)

  enable_debug_logging()

  # Best effort to unmount prior to shutdown.
  run(['sync'], check=False)
  run(['umount', '/mnt/dev'], check=False)
  run(['umount', '/mnt'], check=False)

  logging.success('Package %s installed successfully', package_name)


if __name__ == '__main__':
  try:
    main()
  except subprocess.CalledProcessError as e:
    logging.info('stdout: %s', e.stdout)
    logging.info('stderr: %s', e.stderr)
    logging.error('failed to execute cmd: %s', e)
  except Exception as e:
    logging.error('%s', e)
