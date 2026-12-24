#!/bin/bash
# Copyright 2017 Google Inc. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
set -x

function serialOutputPrefixedKeyValue() {
  stdbuf -oL echo "$1: <serial-output key:'$2' value:'$3'>"
}

function validate_disk_name() {
  [[ "$1" =~ ^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$ ]]
}

# Verify VM has access to Google APIs
curl --silent --fail "https://www.googleapis.com/discovery/v1/apis" &> /dev/null;
if [[ $? -ne 0 ]]; then
  echo "ExportFailed: Cannot access Google APIs. Ensure that VPC settings allow VMs to access Google APIs either via external IP or Private Google Access. More info at: https://cloud.google.com/vpc/docs/configure-private-google-access"
  exit
fi

BYTES_1GB=1073741824
URL="http://metadata/computeMetadata/v1/instance/attributes"
GS_PATH=$(curl -f -H Metadata-Flavor:Google ${URL}/gcs-path)
FORMAT=$(curl -f -H Metadata-Flavor:Google ${URL}/format)
DISK_RESIZING_MON=$(curl -f -H Metadata-Flavor:Google ${URL}/resizing-script-name)
SOURCE_DISK_NAME=$(curl -f -H Metadata-Flavor:Google ${URL}/source-disk-name)
BUFFER_DISK_NAME=$(curl -f -H Metadata-Flavor:Google ${URL}/buffer-disk-name)
if ! validate_disk_name "${SOURCE_DISK_NAME}" || ! validate_disk_name "${BUFFER_DISK_NAME}"; then
  echo "ExportFailed: Invalid disk name."
  exit 1
fi
SOURCE_DISK=$(readlink -f -- "/dev/disk/by-id/google-${SOURCE_DISK_NAME}")
BUFFER_DISK=$(readlink -f -- "/dev/disk/by-id/google-${BUFFER_DISK_NAME}")
if [[ ! -b "${SOURCE_DISK}" || ! -b "${BUFFER_DISK}" ]]; then
  echo "ExportFailed: Disk is not a block device."
  exit 1
fi
if [[ ! "${FORMAT}" =~ ^(raw|qcow2|qcow|vmdk|vdi|vhdx|qed|vpc)$ ]]; then
  echo "ExportFailed: Invalid format."
  exit 1
fi

if [[ ! "${GS_PATH}" =~ ^gs://[a-z0-9][-_.a-z0-9]*/[^[:space:]?*\[]+$ ||
      "/${GS_PATH#gs://}/" == */../* ||
      "/${GS_PATH#gs://}/" == */./* ||
      "/${GS_PATH#gs://}/" == *//* ]]; then
  echo "ExportFailed: Invalid gcs-path."
  exit 1
fi
# Strip gs://
IMAGE_OUTPUT_PATH="${GS_PATH#gs://}"
# Create dir for output
OUTS_PATH="${IMAGE_OUTPUT_PATH%/*}"
mkdir -p -- "/gs/${OUTS_PATH}"

# Prepare disk size info.
# 1. Disk image size info.
SIZE_BYTES=$(lsblk --output=size -b -- "${SOURCE_DISK}" | sed -n 2p)
# 2. Round up to the next GB.
SIZE_OUTPUT_GB=$(awk "BEGIN {print int(((${SIZE_BYTES}-1)/${BYTES_1GB}) + 1)}")
# 3. Add 5GB of additional space to max size to prevent the corner case that output
# file is slightly larger than source disk.
MAX_BUFFER_DISK_SIZE_GB=$(awk "BEGIN {print int(${SIZE_OUTPUT_GB} + 5)}")

set +x
serialOutputPrefixedKeyValue "GCEExport" "source-size-gb" "${SIZE_OUTPUT_GB}"
set -x

# Prepare buffer disk.
echo "GCEExport: Initializing buffer disk for qemu-img output..."
mkfs.ext4 -- "${BUFFER_DISK}"
mount -- "${BUFFER_DISK}" "/gs/${OUTS_PATH}"
if [[ $? -ne 0 ]]; then
  echo "ExportFailed: Failed to prepare buffer disk by mkfs + mount."
fi

# Fetch disk size monitor script from GCS
if [[ ! "${DISK_RESIZING_MON}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
  echo "ExportFailed: Invalid resizing script name."
  exit 1
fi
DISK_RESIZING_MON_GCS_PATH="gs://${OUTS_PATH%/*}/sources/${DISK_RESIZING_MON}"
DISK_RESIZING_MON_LOCAL_PATH="/gs/disk_resizing_mon.sh"
echo "GCEExport: Copying disk size monitor script..."
if ! out=$(gcloud storage cp -- "${DISK_RESIZING_MON_GCS_PATH}" "${DISK_RESIZING_MON_LOCAL_PATH}" 2>&1); then
  echo "ExportFailed: Failed to copy disk size monitor script.[Privacy-> Error: ${out} <-Privacy]"
  exit 1
fi
echo "${out}"

echo "GCEExport: Launching disk size monitor in background..."
chmod +x -- "${DISK_RESIZING_MON_LOCAL_PATH}"
"${DISK_RESIZING_MON_LOCAL_PATH}" "${MAX_BUFFER_DISK_SIZE_GB}" &

echo "GCEExport: Exporting disk of size ${SIZE_OUTPUT_GB}GB and format ${FORMAT}."
if ! out=$(qemu-img convert -f raw -p -O "${FORMAT}" "${SOURCE_DISK}" "/gs/${IMAGE_OUTPUT_PATH}" 2>&1); then
  echo "ExportFailed: Failed to export disk source to GCS [Privacy-> ${GS_PATH} <-Privacy] due to qemu-img error: [Privacy-> ${out} <-Privacy]"
  exit 1
fi
echo "${out}"

# Exported image size info.
TARGET_SIZE_BYTES=$(du -b -- "/gs/${IMAGE_OUTPUT_PATH}" | awk '{print $1}')
TARGET_SIZE_GB=$(awk "BEGIN {print int(((${TARGET_SIZE_BYTES}-1)/${BYTES_1GB}) + 1)}")
set +x
serialOutputPrefixedKeyValue "GCEExport" "target-size-gb" "${TARGET_SIZE_GB}"
set -x

echo "GCEExport: Copying output image to target GCS path..."
gcloud storage cp -- "/gs/${IMAGE_OUTPUT_PATH}" "${GS_PATH}" 2>gsutil_err.txt
if [[ $? -ne 0 ]] ; then
  echo "ExportFailed: Failed to copy output image to GCS [Privacy-> ${GS_PATH}, error: $(<gsutil_err.txt) <-Privacy]"
  exit
fi
echo "export success"
cat gsutil_err.txt
sync
